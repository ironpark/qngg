/* --- Dedicated WebAssembly RegExp JIT runtime support --- */

typedef int32_t (*JSAOTRegExpFunc)(
    JSContext *ctx,
    uint32_t *capture,
    const uint8_t *cbuf,
    uint32_t cindex,
    uint32_t clen,
    uint32_t cbuf_type,
    uint32_t *bt_stack,
    uint32_t bt_cap);

#define QJS_REGEXP_CACHE_SETS      256u
#define QJS_REGEXP_CACHE_WAYS      4u
#define QJS_REGEXP_CACHE_TOTAL     (QJS_REGEXP_CACHE_SETS * QJS_REGEXP_CACHE_WAYS)
#define QJS_REGEXP_CONTENT_SETS    64u
#define QJS_REGEXP_CONTENT_WAYS    2u
#define QJS_REGEXP_CONTENT_TOTAL   (QJS_REGEXP_CONTENT_SETS * QJS_REGEXP_CONTENT_WAYS)
#define QJS_REGEXP_CONTENT_MAX_BC  64u
#define QJS_REGEXP_SLOT_DECLINED   0xFFFFFFFFu
#define QJS_REGEXP_JIT_FALLBACK    (-100)
#define QJS_REGEXP_BT_STACK_WORDS  8192u

typedef struct QJSRegExpCacheEntry {
    const uint8_t *bc_buf;
    uint32_t bc_len;
    uint32_t aot_slot;
    uint16_t call_count;
    uint16_t lru;
} QJSRegExpCacheEntry;

typedef struct QJSRegExpContentEntry {
    uint32_t hash;
    uint32_t aot_slot;
    uint16_t bc_len;
    uint16_t lru;
    uint8_t  bc[QJS_REGEXP_CONTENT_MAX_BC];
} QJSRegExpContentEntry;

typedef struct QJSRegExpCache {
    uint32_t active_entries;
    uint16_t lru_clock;
    uint16_t pad;
    QJSRegExpCacheEntry entries[QJS_REGEXP_CACHE_TOTAL];
    QJSRegExpContentEntry content[QJS_REGEXP_CONTENT_TOTAL];
} QJSRegExpCache;

static inline uint32_t qjs_regexp_hash(const uint8_t *bc_buf)
{
    return (((uint32_t)(uintptr_t)bc_buf) * 2654435761u) >> 24;
}

static uint32_t qjs_regexp_content_hash(const uint8_t *bc_buf, uint32_t bc_len)
{
    uint32_t h = 2166136261u;
    for (uint32_t i = 0; i < bc_len; i++) {
        h ^= bc_buf[i];
        h *= 16777619u;
    }
    return h;
}

static uint32_t qjs_regexp_content_lookup(QJSRegExpCache *cache,
                                          const uint8_t *bc_buf,
                                          uint32_t bc_len, uint16_t now)
{
    if (bc_len == 0 || bc_len > QJS_REGEXP_CONTENT_MAX_BC)
        return 0;
    uint32_t h = qjs_regexp_content_hash(bc_buf, bc_len);
    uint32_t base = (h & (QJS_REGEXP_CONTENT_SETS - 1u)) * QJS_REGEXP_CONTENT_WAYS;
    for (uint32_t w = 0; w < QJS_REGEXP_CONTENT_WAYS; w++) {
        QJSRegExpContentEntry *c = &cache->content[base + w];
        if (c->aot_slot != 0 && c->hash == h && c->bc_len == bc_len &&
            memcmp(c->bc, bc_buf, bc_len) == 0) {
            c->lru = now;
            return c->aot_slot;
        }
    }
    return 0;
}

static void qjs_regexp_content_store(QJSRegExpCache *cache,
                                     const uint8_t *bc_buf,
                                     uint32_t bc_len, uint32_t slot,
                                     uint16_t now)
{
    if (slot == 0 || bc_len == 0 || bc_len > QJS_REGEXP_CONTENT_MAX_BC)
        return;
    uint32_t h = qjs_regexp_content_hash(bc_buf, bc_len);
    uint32_t base = (h & (QJS_REGEXP_CONTENT_SETS - 1u)) * QJS_REGEXP_CONTENT_WAYS;
    QJSRegExpContentEntry *target = &cache->content[base];
    uint16_t best_age = 0;
    for (uint32_t w = 0; w < QJS_REGEXP_CONTENT_WAYS; w++) {
        QJSRegExpContentEntry *c = &cache->content[base + w];
        if (c->aot_slot == 0 ||
            (c->hash == h && c->bc_len == bc_len && memcmp(c->bc, bc_buf, bc_len) == 0)) {
            target = c;
            break;
        }
        uint16_t age = (uint16_t)(now - c->lru);
        if (age >= best_age) {
            best_age = age;
            target = c;
        }
    }
    target->hash = h;
    target->aot_slot = slot;
    target->bc_len = (uint16_t)bc_len;
    target->lru = now;
    memcpy(target->bc, bc_buf, bc_len);
}

static void qjs_clear_regexp_cache(JSRuntime *rt)
{
    if (rt && rt->aot_regexp_cache) {
        memset(rt->aot_regexp_cache, 0, sizeof(QJSRegExpCache));
    }
}

static void qjs_free_regexp_cache(JSRuntime *rt)
{
    if (!rt)
        return;
    if (rt->aot_regexp_cache) {
        free(rt->aot_regexp_cache);
        rt->aot_regexp_cache = NULL;
    }
    if (rt->aot_regexp_stack) {
        free(rt->aot_regexp_stack);
        rt->aot_regexp_stack = NULL;
    }
    if (rt->regexp_proto_cache) {
        free(rt->regexp_proto_cache);
        rt->regexp_proto_cache = NULL;
    }
}

static void qjs_regexp_invalidate_bc(JSRuntime *rt, const uint8_t *bc_buf)
{
    if (likely(!rt || !rt->aot_regexp_cache || !bc_buf))
        return;
    QJSRegExpCache *cache = (QJSRegExpCache *)rt->aot_regexp_cache;
    if (cache->active_entries == 0)
        return;
    uint32_t base = qjs_regexp_hash(bc_buf) * QJS_REGEXP_CACHE_WAYS;
    for (uint32_t w = 0; w < QJS_REGEXP_CACHE_WAYS; w++) {
        QJSRegExpCacheEntry *e = &cache->entries[base + w];
        if (e->bc_buf == bc_buf) {
            e->bc_buf = NULL;
            e->bc_len = 0;
            e->aot_slot = 0;
            e->call_count = 0;
            if (cache->active_entries > 0)
                cache->active_entries--;
            return;
        }
    }
}

static void qjs_regexp_invalidate_slot(JSRuntime *rt, uint32_t slot)
{
    if (!rt || !rt->aot_regexp_cache || slot == 0)
        return;
    QJSRegExpCache *cache = (QJSRegExpCache *)rt->aot_regexp_cache;
    for (uint32_t i = 0; i < QJS_REGEXP_CACHE_TOTAL; i++) {
        QJSRegExpCacheEntry *e = &cache->entries[i];
        if (e->aot_slot == slot) {
            e->aot_slot = 0;
            e->call_count = 0;
        }
    }
    for (uint32_t i = 0; i < QJS_REGEXP_CONTENT_TOTAL; i++) {
        if (cache->content[i].aot_slot == slot)
            cache->content[i].aot_slot = 0;
    }
}

static uint32_t qjs_unbind_regexp_slots(JSRuntime *rt, const uint32_t *slots,
                                        uint32_t count, bool sorted)
{
    if (!rt || !rt->aot_regexp_cache || !slots || count == 0)
        return 0;
    QJSRegExpCache *cache = (QJSRegExpCache *)rt->aot_regexp_cache;
    uint32_t unbound = 0;
    for (uint32_t i = 0; i < QJS_REGEXP_CACHE_TOTAL; i++) {
        QJSRegExpCacheEntry *e = &cache->entries[i];
        if (e->aot_slot != 0 && e->aot_slot != QJS_REGEXP_SLOT_DECLINED &&
            qjs_slot_in_list(e->aot_slot, slots, count, sorted)) {
            e->aot_slot = 0;
            e->call_count = 0;
            unbound++;
        }
    }
    for (uint32_t i = 0; i < QJS_REGEXP_CONTENT_TOTAL; i++) {
        uint32_t s = cache->content[i].aot_slot;
        if (s != 0 && s != QJS_REGEXP_SLOT_DECLINED &&
            qjs_slot_in_list(s, slots, count, sorted)) {
            cache->content[i].aot_slot = 0;
        }
    }
    return unbound;
}

QJS_AOT_EXPORT void QJS_SetRegExpThreshold(JSContext *ctx, uint32_t threshold)
{
    if (!ctx || !ctx->rt)
        return;
    if (threshold == 0) {
        ctx->rt->aot_regexp_threshold = 0;
        qjs_free_regexp_cache(ctx->rt);
        return;
    }
    if (threshold >= 0xFFFFu)
        threshold = 0xFFFEu;
    ctx->rt->aot_regexp_threshold = (uint16_t)threshold;
}

QJS_AOT_EXPORT uint32_t QJS_GetRegExpThreshold(JSContext *ctx)
{
    if (!ctx || !ctx->rt)
        return 0;
    return (uint32_t)ctx->rt->aot_regexp_threshold;
}

QJS_AOT_EXPORT uint32_t qjs_rt_lre_canonicalize(uint32_t c, int32_t is_unicode)
{
    return (uint32_t)lre_canonicalize(c, is_unicode != 0);
}

QJS_AOT_EXPORT int32_t qjs_rt_lre_is_space_non_ascii(uint32_t c)
{
    return lre_is_space_non_ascii(c);
}

QJS_AOT_EXPORT int32_t qjs_rt_lre_check_timeout(JSContext *ctx)
{
    return lre_check_timeout(ctx);
}

static int qjs_lre_exec_jit(JSContext *ctx, JSRuntime *rt, uint8_t **capture,
                            const uint8_t *bc_buf, uint32_t bc_len,
                            const uint8_t *cbuf, int cindex, int clen,
                            int cbuf_type)
{
    QJSRegExpCache *cache = (QJSRegExpCache *)rt->aot_regexp_cache;
    if (unlikely(!cache)) {
        cache = (QJSRegExpCache *)calloc(1, sizeof(QJSRegExpCache));
        if (!cache)
            return lre_exec(capture, bc_buf, cbuf, cindex, clen, cbuf_type, ctx);
        rt->aot_regexp_cache = cache;
    }

    uint32_t base = qjs_regexp_hash(bc_buf) * QJS_REGEXP_CACHE_WAYS;
    QJSRegExpCacheEntry *entry = NULL;
    QJSRegExpCacheEntry *empty_slot = NULL;
    QJSRegExpCacheEntry *lru_slot = &cache->entries[base];
    uint16_t best_age = 0;
    uint16_t now = ++cache->lru_clock;

    for (uint32_t w = 0; w < QJS_REGEXP_CACHE_WAYS; w++) {
        QJSRegExpCacheEntry *e = &cache->entries[base + w];
        if (e->bc_buf == bc_buf && e->bc_len == bc_len) {
            entry = e;
            break;
        }
        if (e->bc_buf == NULL) {
            if (!empty_slot)
                empty_slot = e;
        } else {
            uint16_t age = (uint16_t)(now - e->lru);
            if (age >= best_age) {
                best_age = age;
                lru_slot = e;
            }
        }
    }

    if (!entry) {
        entry = empty_slot ? empty_slot : lru_slot;
        if (entry->bc_buf == NULL)
            cache->active_entries++;
        entry->bc_buf = bc_buf;
        entry->bc_len = bc_len;
        entry->aot_slot = qjs_regexp_content_lookup(cache, bc_buf, bc_len, now);
        entry->call_count = 0;
    }
    entry->lru = now;

    uint32_t slot = entry->aot_slot;
    if (unlikely(slot == 0)) {
        if (entry->call_count < 0xFFFFu)
            entry->call_count++;
        if (entry->call_count >= rt->aot_regexp_threshold && !aot_in_tierup) {
            aot_in_tierup = true;
            uint32_t evicted_slot = 0;
            slot = jsHostCompileRegExp(bc_buf, bc_len, &evicted_slot);
            aot_in_tierup = false;
            if (evicted_slot != 0)
                qjs_regexp_invalidate_slot(rt, evicted_slot);
            if (slot != 0) {
                entry->aot_slot = slot;
                qjs_regexp_content_store(cache, bc_buf, bc_len, slot, now);
            } else {
                entry->aot_slot = QJS_REGEXP_SLOT_DECLINED;
                qjs_regexp_content_store(cache, bc_buf, bc_len, QJS_REGEXP_SLOT_DECLINED, now);
                return lre_exec(capture, bc_buf, cbuf, cindex, clen, cbuf_type, ctx);
            }
        } else {
            return lre_exec(capture, bc_buf, cbuf, cindex, clen, cbuf_type, ctx);
        }
    } else if (unlikely(slot == QJS_REGEXP_SLOT_DECLINED)) {
        return lre_exec(capture, bc_buf, cbuf, cindex, clen, cbuf_type, ctx);
    }

    uint32_t *bt_stack = rt->aot_regexp_stack;
    if (unlikely(!bt_stack)) {
        bt_stack = (uint32_t *)malloc(QJS_REGEXP_BT_STACK_WORDS * sizeof(uint32_t));
        if (!bt_stack)
            return lre_exec(capture, bc_buf, cbuf, cindex, clen, cbuf_type, ctx);
        rt->aot_regexp_stack = bt_stack;
    }

    int eff_type = cbuf_type;
    if (eff_type == 1 &&
        (lre_get_flags(bc_buf) & (LRE_FLAG_UNICODE | LRE_FLAG_UNICODE_SETS))) {
        eff_type = 2;
    }

    int32_t ret = ((JSAOTRegExpFunc)(uintptr_t)slot)(
        ctx, (uint32_t *)capture, cbuf,
        (uint32_t)cindex, (uint32_t)clen, (uint32_t)eff_type,
        bt_stack, QJS_REGEXP_BT_STACK_WORDS);
    if (likely(ret != QJS_REGEXP_JIT_FALLBACK))
        return ret;

    return lre_exec(capture, bc_buf, cbuf, cindex, clen, cbuf_type, ctx);
}

static int qjs_lre_exec(JSContext *ctx, uint8_t **capture,
                        const uint8_t *bc_buf, uint32_t bc_len,
                        const uint8_t *cbuf, int cindex, int clen,
                        int cbuf_type)
{
    JSRuntime *rt = ctx->rt;
    if (likely(rt->aot_regexp_threshold == 0))
        return lre_exec(capture, bc_buf, cbuf, cindex, clen, cbuf_type, ctx);
    return qjs_lre_exec_jit(ctx, rt, capture, bc_buf, bc_len,
                            cbuf, cindex, clen, cbuf_type);
}

/* =========================================================================
 * C-level RegExp Fast Paths (test, [Symbol.split], [Symbol.replace], [Symbol.match])
 * ========================================================================= */

typedef struct QJSRegExpProtoCache {
    JSContext *ctx;
    JSObject *proto;
    JSObject *ctor;
    uint32_t proto_shape_id;
    uint32_t ctor_shape_id;
    uint16_t exec_idx;
    uint16_t ctor_idx;
    uint16_t flags_idx;
    uint16_t match_idx;
    uint16_t replace_idx;
    uint16_t split_idx;
    uint16_t species_idx;
    uint16_t flag_idx[8];
    uint8_t has_exec;
    uint8_t has_ctor;
    uint8_t has_flags;
    uint8_t has_match;
    uint8_t has_replace;
    uint8_t has_split;
    uint8_t has_species;
    uint8_t has_all_flag_getters;
} QJSRegExpProtoCache;

static const int qjs_regexp_flag_masks[8] = {
    LRE_FLAG_INDICES,
    LRE_FLAG_GLOBAL,
    LRE_FLAG_IGNORECASE,
    LRE_FLAG_MULTILINE,
    LRE_FLAG_DOTALL,
    LRE_FLAG_UNICODE,
    LRE_FLAG_UNICODE_SETS,
    LRE_FLAG_STICKY,
};

static const char *const qjs_regexp_flag_names[8] = {
    "hasIndices",
    "global",
    "ignoreCase",
    "multiline",
    "dotAll",
    "unicode",
    "unicodeSets",
    "sticky",
};

static inline bool qjs_is_cfunc_generic(JSValueConst v, JSCFunction *fn)
{
    if (unlikely(JS_VALUE_GET_TAG(v) != JS_TAG_OBJECT))
        return false;
    JSObject *p = JS_VALUE_GET_OBJ(v);
    return p->class_id == JS_CLASS_C_FUNCTION &&
           p->u.cfunc.cproto == JS_CFUNC_generic &&
           p->u.cfunc.c_function.generic == fn;
}

static inline bool qjs_is_cfunc_getter(JSObject *p,
                                       JSValue (*fn)(JSContext *, JSValueConst))
{
    return p != NULL &&
           p->class_id == JS_CLASS_C_FUNCTION &&
           p->u.cfunc.cproto == JS_CFUNC_getter &&
           p->u.cfunc.c_function.getter == fn;
}

static inline bool qjs_is_cfunc_getter_magic(JSObject *p,
                                             JSValue (*fn)(JSContext *, JSValueConst, int),
                                             int magic)
{
    return p != NULL &&
           p->class_id == JS_CLASS_C_FUNCTION &&
           p->u.cfunc.cproto == JS_CFUNC_getter_magic &&
           p->u.cfunc.magic == magic &&
           p->u.cfunc.c_function.getter_magic == fn;
}

static inline bool qjs_atom_eq_cstr(JSRuntime *rt, JSAtom atom, const char *name)
{
    if (__JS_AtomIsTaggedInt(atom) || atom >= (uint32_t)rt->atom_size)
        return false;
    JSAtomStruct *a = rt->atom_array[atom];
    if (atom_is_free(a) || a->is_wide_char)
        return false;
    size_t n = strlen(name);
    return a->len == n && memcmp(str8(a), name, n) == 0;
}

static QJSRegExpProtoCache *qjs_regexp_proto_cache_get(JSContext *ctx)
{
    JSRuntime *rt = ctx->rt;
    JSObject *proto = object_or_null(ctx->class_proto[JS_CLASS_REGEXP]);
    JSObject *ctor = object_or_null(ctx->regexp_ctor);
    if (unlikely(!proto || !ctor || proto->is_exotic || ctor->is_exotic))
        return NULL;
    uint32_t p_sid = proto->shape->shape_id;
    uint32_t c_sid = ctor->shape->shape_id;
    if (unlikely(p_sid == 0 || c_sid == 0))
        return NULL;

    QJSRegExpProtoCache *c = (QJSRegExpProtoCache *)rt->regexp_proto_cache;
    if (likely(c && c->ctx == ctx && c->proto == proto && c->ctor == ctor &&
               c->proto_shape_id == p_sid && c->ctor_shape_id == c_sid)) {
        return c;
    }

    if (!c) {
        c = (QJSRegExpProtoCache *)calloc(1, sizeof(QJSRegExpProtoCache));
        if (!c)
            return NULL;
        rt->regexp_proto_cache = c;
    } else {
        memset(c, 0, sizeof(QJSRegExpProtoCache));
    }

    c->ctx = ctx;
    c->proto = proto;
    c->ctor = ctor;
    c->proto_shape_id = p_sid;
    c->ctor_shape_id = c_sid;

    JSShape *psh = proto->shape;
    JSShapeProperty *prs = get_shape_prop(psh);
    uint8_t flags_found = 0;
    for (int i = 0; i < psh->prop_count; i++, prs++) {
        JSAtom atom = prs->atom;
        if (atom == JS_ATOM_NULL)
            continue;
        int tmask = prs->flags & JS_PROP_TMASK;
        if (atom == JS_ATOM_exec) {
            if (tmask == JS_PROP_NORMAL) {
                c->exec_idx = (uint16_t)i;
                c->has_exec = 1;
            }
        } else if (atom == JS_ATOM_constructor) {
            if (tmask == JS_PROP_NORMAL) {
                c->ctor_idx = (uint16_t)i;
                c->has_ctor = 1;
            }
        } else if (atom == JS_ATOM_flags) {
            if (tmask == JS_PROP_GETSET) {
                c->flags_idx = (uint16_t)i;
                c->has_flags = 1;
            }
        } else if (atom == JS_ATOM_Symbol_match) {
            if (tmask == JS_PROP_NORMAL) {
                c->match_idx = (uint16_t)i;
                c->has_match = 1;
            }
        } else if (atom == JS_ATOM_Symbol_replace) {
            if (tmask == JS_PROP_NORMAL) {
                c->replace_idx = (uint16_t)i;
                c->has_replace = 1;
            }
        } else if (atom == JS_ATOM_Symbol_split) {
            if (tmask == JS_PROP_NORMAL) {
                c->split_idx = (uint16_t)i;
                c->has_split = 1;
            }
        } else if (tmask == JS_PROP_GETSET) {
            for (int f = 0; f < 8; f++) {
                if (!(flags_found & (1u << f)) &&
                    qjs_atom_eq_cstr(rt, atom, qjs_regexp_flag_names[f])) {
                    c->flag_idx[f] = (uint16_t)i;
                    flags_found |= (uint8_t)(1u << f);
                    break;
                }
            }
        }
    }
    c->has_all_flag_getters = (flags_found == 0xFFu);

    JSProperty *spr;
    JSShapeProperty *sprs = find_own_property(&spr, ctor, JS_ATOM_Symbol_species);
    if (sprs && (sprs->flags & JS_PROP_TMASK) == JS_PROP_GETSET) {
        c->species_idx = (uint16_t)(spr - ctor->prop);
        c->has_species = 1;
    }

    return c;
}

static inline bool qjs_regexp_check_flags_getters(const QJSRegExpProtoCache *c)
{
    if (unlikely(!c->has_flags || !c->has_all_flag_getters))
        return false;
    JSObject *proto = c->proto;
    if (unlikely(!qjs_is_cfunc_getter(proto->prop[c->flags_idx].u.getset.getter,
                                      js_regexp_get_flags))) {
        return false;
    }
    for (int f = 0; f < 8; f++) {
        if (unlikely(!qjs_is_cfunc_getter_magic(proto->prop[c->flag_idx[f]].u.getset.getter,
                                                js_regexp_get_flag,
                                                qjs_regexp_flag_masks[f]))) {
            return false;
        }
    }
    return true;
}

static bool qjs_string_is_fast_regexp_method(JSContext *ctx, JSValueConst obj,
                                             JSAtom sym_atom)
{
    JSObject *p = JS_VALUE_GET_OBJ(obj);
    if (unlikely(p->class_id != JS_CLASS_REGEXP || p->shape != ctx->regexp_shape))
        return false;
    QJSRegExpProtoCache *c = qjs_regexp_proto_cache_get(ctx);
    if (unlikely(!c))
        return false;
    if (sym_atom == JS_ATOM_Symbol_replace) {
        return c->has_replace &&
               qjs_is_cfunc_generic(c->proto->prop[c->replace_idx].u.value,
                                    js_regexp_Symbol_replace);
    }
    if (sym_atom == JS_ATOM_Symbol_split) {
        return c->has_split &&
               qjs_is_cfunc_generic(c->proto->prop[c->split_idx].u.value,
                                    js_regexp_Symbol_split);
    }
    if (sym_atom == JS_ATOM_Symbol_match) {
        return c->has_match &&
               qjs_is_cfunc_generic(c->proto->prop[c->match_idx].u.value,
                                    js_regexp_Symbol_match);
    }
    return false;
}

static inline void qjs_throw_lre_error(JSContext *ctx, int rc)
{
    switch (rc) {
    case LRE_RET_TIMEOUT:
        JS_ThrowInterrupted(ctx);
        break;
    case LRE_RET_MEMORY_ERROR:
        JS_ThrowOutOfMemory(ctx);
        break;
    case LRE_RET_BYTECODE_ERROR:
        JS_ThrowInternalError(ctx, "corrupted bytecode in regexp execution");
        break;
    default:
        abort();
    }
}

static inline int qjs_fast_array_push(JSContext *ctx, JSObject *ap,
                                      uint32_t *plen, JSValue val)
{
    uint32_t n = *plen;
    if (unlikely(n >= ap->u.array.u1.size)) {
        if (unlikely(expand_fast_array(ctx, ap, n + 1))) {
            JS_FreeValue(ctx, val);
            return -1;
        }
    }
    qjs_array_note_store(ap, val);
    ap->u.array.u.values[n] = val;
    ap->u.array.count = n + 1;
    *plen = n + 1;
    return 0;
}

static JSValue qjs_regexp_test_fast(JSContext *ctx, JSValueConst this_val,
                                    JSValueConst arg)
{
    if (unlikely(JS_VALUE_GET_TAG(this_val) != JS_TAG_OBJECT))
        return JS_UNINITIALIZED;
    JSObject *p = JS_VALUE_GET_OBJ(this_val);
    if (unlikely(p->class_id != JS_CLASS_REGEXP || p->shape != ctx->regexp_shape))
        return JS_UNINITIALIZED;
    QJSRegExpProtoCache *c = qjs_regexp_proto_cache_get(ctx);
    if (unlikely(!c || !c->has_exec ||
                 !qjs_is_cfunc_generic(c->proto->prop[c->exec_idx].u.value,
                                       js_regexp_exec))) {
        return JS_UNINITIALIZED;
    }

    JSValue str_val = JS_ToString(ctx, arg);
    if (unlikely(JS_IsException(str_val)))
        return JS_EXCEPTION;

    /* If arg was not already a string, arg.toString() could have mutated p or RegExp.prototype. */
    if (unlikely(!JS_IsString(arg))) {
        c = qjs_regexp_proto_cache_get(ctx);
        if (unlikely(p->shape != ctx->regexp_shape || !c || !c->has_exec ||
                     !qjs_is_cfunc_generic(c->proto->prop[c->exec_idx].u.value,
                                           js_regexp_exec))) {
            JSValue val = JS_RegExpExec(ctx, this_val, str_val);
            JS_FreeValue(ctx, str_val);
            if (JS_IsException(val))
                return JS_EXCEPTION;
            bool ret = !JS_IsNull(val);
            JS_FreeValue(ctx, val);
            return js_bool(ret);
        }
    }

    int64_t last_index;
    JSValue li_val = p->prop[0].u.value;
    if (likely(JS_VALUE_GET_TAG(li_val) == JS_TAG_INT)) {
        int32_t li = JS_VALUE_GET_INT(li_val);
        last_index = li < 0 ? 0 : li;
    } else {
        if (unlikely(JS_ToLengthFree(ctx, &last_index, js_dup(li_val)))) {
            JS_FreeValue(ctx, str_val);
            return JS_EXCEPTION;
        }
    }

    JSRegExp *re = &p->u.regexp;
    uint8_t *re_bytecode = str8(re->bytecode);
    int re_flags = lre_get_flags(re_bytecode);
    if ((re_flags & (LRE_FLAG_GLOBAL | LRE_FLAG_STICKY)) == 0)
        last_index = 0;

    JSString *str = JS_VALUE_GET_STRING(str_val);
    int alloc_count = lre_get_alloc_count(re_bytecode);
    uint8_t *capture_buf[32];
    uint8_t **capture = NULL;
    if (alloc_count > 0) {
        if (likely((unsigned)alloc_count <= countof(capture_buf))) {
            capture = capture_buf;
        } else {
            capture = js_malloc(ctx, sizeof(capture[0]) * alloc_count);
            if (unlikely(!capture)) {
                JS_FreeValue(ctx, str_val);
                return JS_EXCEPTION;
            }
        }
    }

    int shift = str->is_wide_char;
    uint8_t *str_buf = str8(str);
    int rc;
    if (last_index > str->len) {
        rc = 2;
    } else {
        rc = qjs_lre_exec(ctx, capture, re_bytecode, re->bytecode->len,
                          str_buf, (int)last_index, str->len, shift);
    }

    JSValue ret;
    if (rc == 1) {
        if (re_flags & (LRE_FLAG_GLOBAL | LRE_FLAG_STICKY)) {
            JSValue new_li = js_int32((capture[1] - str_buf) >> shift);
            if (likely(p->shape == ctx->regexp_shape)) {
                set_value(ctx, &p->prop[0].u.value, new_li);
            } else if (JS_SetProperty(ctx, this_val, JS_ATOM_lastIndex, new_li) < 0) {
                ret = JS_EXCEPTION;
                goto done;
            }
        }
        ret = JS_TRUE;
    } else if (rc >= 0) {
        if (rc == 2 || (re_flags & (LRE_FLAG_GLOBAL | LRE_FLAG_STICKY))) {
            if (likely(p->shape == ctx->regexp_shape)) {
                set_value(ctx, &p->prop[0].u.value, js_int32(0));
            } else if (JS_SetProperty(ctx, this_val, JS_ATOM_lastIndex, js_int32(0)) < 0) {
                ret = JS_EXCEPTION;
                goto done;
            }
        }
        ret = JS_FALSE;
    } else {
        qjs_throw_lre_error(ctx, rc);
        ret = JS_EXCEPTION;
    }

done:
    JS_FreeValue(ctx, str_val);
    if (capture != capture_buf)
        js_free(ctx, capture);
    return ret;
}

static JSValue qjs_regexp_symbol_split_fast(JSContext *ctx, JSValueConst rx,
                                            JSValueConst arg0, JSValueConst arg1)
{
    JSObject *re_obj = JS_VALUE_GET_OBJ(rx);
    if (unlikely(re_obj->class_id != JS_CLASS_REGEXP ||
                 re_obj->shape != ctx->regexp_shape)) {
        return JS_UNINITIALIZED;
    }
    if (unlikely(!JS_IsString(arg0)))
        return JS_UNINITIALIZED;
    uint32_t arg1_tag = JS_VALUE_GET_TAG(arg1);
    if (unlikely(arg1_tag != JS_TAG_UNDEFINED &&
                 arg1_tag != JS_TAG_INT &&
                 !JS_TAG_IS_FLOAT64(arg1_tag))) {
        return JS_UNINITIALIZED;
    }

    QJSRegExpProtoCache *c = qjs_regexp_proto_cache_get(ctx);
    if (unlikely(!c || !c->has_exec || !c->has_ctor ||
                 !c->has_match || !c->has_species)) {
        return JS_UNINITIALIZED;
    }
    if (unlikely(!qjs_is_cfunc_generic(c->proto->prop[c->exec_idx].u.value,
                                       js_regexp_exec) ||
                 c->proto->prop[c->ctor_idx].u.value != ctx->regexp_ctor ||
                 !qjs_is_cfunc_generic(c->proto->prop[c->match_idx].u.value,
                                       js_regexp_Symbol_match) ||
                 !qjs_is_cfunc_getter(c->ctor->prop[c->species_idx].u.getset.getter,
                                      js_get_this) ||
                 !qjs_regexp_check_flags_getters(c))) {
        return JS_UNINITIALIZED;
    }

    uint32_t lim;
    if (arg1_tag == JS_TAG_UNDEFINED) {
        lim = 0xffffffffu;
    } else if (arg1_tag == JS_TAG_INT) {
        lim = (uint32_t)JS_VALUE_GET_INT(arg1);
    } else {
        if (unlikely(JS_ToUint32(ctx, &lim, arg1) < 0))
            return JS_EXCEPTION;
    }

    JSValue str = JS_ToString(ctx, arg0);
    if (unlikely(JS_IsException(str)))
        return JS_EXCEPTION;

    JSValue A = JS_NewArray(ctx);
    if (unlikely(JS_IsException(A))) {
        JS_FreeValue(ctx, str);
        return JS_EXCEPTION;
    }
    if (unlikely(lim == 0)) {
        JS_FreeValue(ctx, str);
        return A;
    }

    JSObject *ap = JS_VALUE_GET_OBJ(A);
    JSString *strp = JS_VALUE_GET_STRING(str);
    JSRegExp *re = &re_obj->u.regexp;
    uint8_t *re_bytecode = str8(re->bytecode);
    uint32_t bc_len = re->bytecode->len;
    int re_flags = lre_get_flags(re_bytecode);
    int unicode_matching = (re_flags & (LRE_FLAG_UNICODE | LRE_FLAG_UNICODE_SETS)) != 0;
    int is_sticky = (re_flags & LRE_FLAG_STICKY) != 0;
    int capture_count = lre_get_capture_count(re_bytecode);
    int alloc_count = lre_get_alloc_count(re_bytecode);

    uint8_t *capture_buf[32];
    uint8_t **capture = NULL;
    if (alloc_count > 0) {
        if (likely((unsigned)alloc_count <= countof(capture_buf))) {
            capture = capture_buf;
        } else {
            capture = js_malloc(ctx, sizeof(capture[0]) * alloc_count);
            if (unlikely(!capture))
                goto exception;
        }
    }

    int shift = strp->is_wide_char;
    uint8_t *str_buf = str8(strp);
    uint32_t size = strp->len;
    uint32_t lengthA = 0;
    uint32_t p = 0, q = 0;

    if (size == 0) {
        int rc = qjs_lre_exec(ctx, capture, re_bytecode, bc_len, str_buf, 0, 0, shift);
        if (unlikely(rc < 0)) {
            qjs_throw_lre_error(ctx, rc);
            goto exception;
        }
        if (rc == 0) {
            JSValue sub = js_empty_string(ctx->rt);
            if (unlikely(qjs_fast_array_push(ctx, ap, &lengthA, sub) < 0))
                goto exception;
        }
        goto done;
    }

    while (q < size) {
        int rc = qjs_lre_exec(ctx, capture, re_bytecode, bc_len,
                              str_buf, (int)q, (int)size, shift);
        if (unlikely(rc < 0)) {
            qjs_throw_lre_error(ctx, rc);
            goto exception;
        }
        if (rc == 0) {
            if (!is_sticky)
                break;
            q = string_advance_index(strp, q, unicode_matching);
            continue;
        }
        uint32_t match_start = (uint32_t)((capture[0] - str_buf) >> shift);
        uint32_t e = (uint32_t)((capture[1] - str_buf) >> shift);
        if (!is_sticky && match_start >= size)
            break;
        if (e > size)
            e = size;
        if (e == p) {
            q = string_advance_index(strp, match_start, unicode_matching);
            continue;
        }
        JSValue sub = js_sub_string(ctx, strp, p, match_start);
        if (unlikely(JS_IsException(sub)))
            goto exception;
        if (unlikely(qjs_fast_array_push(ctx, ap, &lengthA, sub) < 0))
            goto exception;
        if (lengthA == lim)
            goto done;
        p = e;
        for (int i = 1; i < capture_count; i++) {
            uint8_t **m = &capture[2 * i];
            if (m[0] && m[1]) {
                int cstart = (int)((m[0] - str_buf) >> shift);
                int cend = (int)((m[1] - str_buf) >> shift);
                sub = js_sub_string(ctx, strp, cstart, cend);
                if (unlikely(JS_IsException(sub)))
                    goto exception;
            } else {
                sub = JS_UNDEFINED;
            }
            if (unlikely(qjs_fast_array_push(ctx, ap, &lengthA, sub) < 0))
                goto exception;
            if (lengthA == lim)
                goto done;
        }
        q = p;
    }

    if (p > size)
        p = size;
    {
        JSValue tail = js_sub_string(ctx, strp, p, size);
        if (unlikely(JS_IsException(tail)))
            goto exception;
        if (unlikely(qjs_fast_array_push(ctx, ap, &lengthA, tail) < 0))
            goto exception;
    }

done:
    ap->prop[0].u.value = js_uint32(lengthA);
    JS_FreeValue(ctx, str);
    if (capture != capture_buf)
        js_free(ctx, capture);
    return A;

exception:
    JS_FreeValue(ctx, A);
    JS_FreeValue(ctx, str);
    if (capture != capture_buf)
        js_free(ctx, capture);
    return JS_EXCEPTION;
}

static JSValue qjs_regexp_symbol_replace_fast(JSContext *ctx, JSValueConst rx,
                                              JSValueConst arg0, JSValueConst rep)
{
    JSObject *re_obj = JS_VALUE_GET_OBJ(rx);
    if (unlikely(re_obj->class_id != JS_CLASS_REGEXP ||
                 re_obj->shape != ctx->regexp_shape)) {
        return JS_UNINITIALIZED;
    }
    if (unlikely(!JS_IsString(arg0) || !JS_IsString(rep)))
        return JS_UNINITIALIZED;

    QJSRegExpProtoCache *c = qjs_regexp_proto_cache_get(ctx);
    if (unlikely(!c || !c->has_exec ||
                 !qjs_is_cfunc_generic(c->proto->prop[c->exec_idx].u.value,
                                       js_regexp_exec) ||
                 !qjs_regexp_check_flags_getters(c))) {
        return JS_UNINITIALIZED;
    }

    JSValue str = JS_ToString(ctx, arg0);
    if (unlikely(JS_IsException(str)))
        return JS_EXCEPTION;
    JSValue rep_val = JS_ToString(ctx, rep);
    if (unlikely(JS_IsException(rep_val))) {
        JS_FreeValue(ctx, str);
        return JS_EXCEPTION;
    }

    JSString *rp = JS_VALUE_GET_STRING(rep_val);
    if (rp->len > 0 && string_indexof_char(rp, '$', 0) >= 0) {
        JS_FreeValue(ctx, rep_val);
        JS_FreeValue(ctx, str);
        return JS_UNINITIALIZED;
    }

    JSRegExp *re = &re_obj->u.regexp;
    uint8_t *re_bytecode = str8(re->bytecode);
    uint32_t bc_len = re->bytecode->len;
    int re_flags = lre_get_flags(re_bytecode);
    int is_global = (re_flags & LRE_FLAG_GLOBAL) != 0;
    int is_sticky = (re_flags & LRE_FLAG_STICKY) != 0;

    int64_t last_index;
    if (is_global) {
        set_value(ctx, &re_obj->prop[0].u.value, js_int32(0));
        last_index = 0;
    } else {
        JSValue li_val = re_obj->prop[0].u.value;
        if (unlikely(JS_VALUE_GET_TAG(li_val) != JS_TAG_INT)) {
            JS_FreeValue(ctx, rep_val);
            JS_FreeValue(ctx, str);
            return JS_UNINITIALIZED;
        }
        int32_t li = JS_VALUE_GET_INT(li_val);
        last_index = is_sticky ? (li < 0 ? 0 : li) : 0;
    }

    JSString *sp = JS_VALUE_GET_STRING(str);
    int alloc_count = lre_get_alloc_count(re_bytecode);
    uint8_t *capture_buf[32];
    uint8_t **capture = NULL;
    if (alloc_count > 0) {
        if (likely((unsigned)alloc_count <= countof(capture_buf))) {
            capture = capture_buf;
        } else {
            capture = js_malloc(ctx, sizeof(capture[0]) * alloc_count);
            if (unlikely(!capture)) {
                JS_FreeValue(ctx, rep_val);
                JS_FreeValue(ctx, str);
                return JS_EXCEPTION;
            }
        }
    }

    int shift = sp->is_wide_char;
    uint8_t *str_buf = str8(sp);
    StringBuffer b_s, *b = &b_s;
    bool buf_inited = false;
    int next_src_pos = 0;

    if (!is_global) {
        int rc;
        if (last_index > sp->len) {
            rc = 2;
        } else {
            rc = qjs_lre_exec(ctx, capture, re_bytecode, bc_len,
                              str_buf, (int)last_index, sp->len, shift);
        }
        if (rc != 1) {
            if (unlikely(rc < 0)) {
                qjs_throw_lre_error(ctx, rc);
                goto fail;
            }
            if (rc == 2 || is_sticky)
                set_value(ctx, &re_obj->prop[0].u.value, js_int32(0));
            JS_FreeValue(ctx, rep_val);
            if (capture != capture_buf)
                js_free(ctx, capture);
            return str;
        }
        int start = (int)((capture[0] - str_buf) >> shift);
        int end = (int)((capture[1] - str_buf) >> shift);
        if (is_sticky)
            set_value(ctx, &re_obj->prop[0].u.value, js_int32(end));
        if (start == 0 && end == (int)sp->len) {
            JS_FreeValue(ctx, str);
            if (capture != capture_buf)
                js_free(ctx, capture);
            return rep_val;
        }
        if (unlikely(string_buffer_init2(ctx, b, sp->len - (end - start) + rp->len,
                                         sp->is_wide_char || rp->is_wide_char))) {
            goto fail;
        }
        buf_inited = true;
        if (start > 0 && string_buffer_concat(b, sp, 0, start))
            goto fail;
        if (rp->len > 0 && string_buffer_concat(b, rp, 0, rp->len))
            goto fail;
        if (end < (int)sp->len && string_buffer_concat(b, sp, end, sp->len))
            goto fail;
        JS_FreeValue(ctx, rep_val);
        JS_FreeValue(ctx, str);
        if (capture != capture_buf)
            js_free(ctx, capture);
        return string_buffer_end(b);
    }

    for (;;) {
        if (last_index > sp->len)
            break;
        int rc = qjs_lre_exec(ctx, capture, re_bytecode, bc_len,
                              str_buf, (int)last_index, sp->len, shift);
        if (rc != 1) {
            if (unlikely(rc < 0)) {
                qjs_throw_lre_error(ctx, rc);
                goto fail;
            }
            break;
        }
        int start = (int)((capture[0] - str_buf) >> shift);
        int end = (int)((capture[1] - str_buf) >> shift);
        if (!buf_inited) {
            if (unlikely(string_buffer_init2(ctx, b, sp->len,
                                             sp->is_wide_char || rp->is_wide_char))) {
                goto fail;
            }
            buf_inited = true;
        }
        if (next_src_pos < start) {
            if (string_buffer_concat(b, sp, next_src_pos, start))
                goto fail;
        }
        if (rp->len > 0) {
            if (string_buffer_concat(b, rp, 0, rp->len))
                goto fail;
        }
        next_src_pos = end;
        if (end == start) {
            if (!(re_flags & (LRE_FLAG_UNICODE | LRE_FLAG_UNICODE_SETS)) ||
                (unsigned)end >= sp->len || !sp->is_wide_char) {
                end++;
            } else {
                string_getc(sp, &end);
            }
        }
        last_index = end;
    }

    if (!buf_inited) {
        JS_FreeValue(ctx, rep_val);
        if (capture != capture_buf)
            js_free(ctx, capture);
        return str;
    }
    if (next_src_pos < (int)sp->len) {
        if (string_buffer_concat(b, sp, next_src_pos, sp->len))
            goto fail;
    }
    JS_FreeValue(ctx, rep_val);
    JS_FreeValue(ctx, str);
    if (capture != capture_buf)
        js_free(ctx, capture);
    return string_buffer_end(b);

fail:
    if (buf_inited)
        string_buffer_free(b);
    JS_FreeValue(ctx, rep_val);
    JS_FreeValue(ctx, str);
    if (capture != capture_buf)
        js_free(ctx, capture);
    return JS_EXCEPTION;
}

static JSValue qjs_regexp_symbol_match_fast(JSContext *ctx, JSValueConst rx,
                                            JSValueConst arg0)
{
    JSObject *re_obj = JS_VALUE_GET_OBJ(rx);
    if (unlikely(re_obj->class_id != JS_CLASS_REGEXP ||
                 re_obj->shape != ctx->regexp_shape)) {
        return JS_UNINITIALIZED;
    }
    if (unlikely(!JS_IsString(arg0)))
        return JS_UNINITIALIZED;

    JSRegExp *re = &re_obj->u.regexp;
    uint8_t *re_bytecode = str8(re->bytecode);
    int re_flags = lre_get_flags(re_bytecode);
    if (!(re_flags & LRE_FLAG_GLOBAL))
        return JS_UNINITIALIZED;

    QJSRegExpProtoCache *c = qjs_regexp_proto_cache_get(ctx);
    if (unlikely(!c || !c->has_exec ||
                 !qjs_is_cfunc_generic(c->proto->prop[c->exec_idx].u.value,
                                       js_regexp_exec) ||
                 !qjs_regexp_check_flags_getters(c))) {
        return JS_UNINITIALIZED;
    }

    JSValue str = JS_ToString(ctx, arg0);
    if (unlikely(JS_IsException(str)))
        return JS_EXCEPTION;

    set_value(ctx, &re_obj->prop[0].u.value, js_int32(0));

    JSString *sp = JS_VALUE_GET_STRING(str);
    uint32_t bc_len = re->bytecode->len;
    int alloc_count = lre_get_alloc_count(re_bytecode);
    uint8_t *capture_buf[32];
    uint8_t **capture = NULL;
    if (alloc_count > 0) {
        if (likely((unsigned)alloc_count <= countof(capture_buf))) {
            capture = capture_buf;
        } else {
            capture = js_malloc(ctx, sizeof(capture[0]) * alloc_count);
            if (unlikely(!capture)) {
                JS_FreeValue(ctx, str);
                return JS_EXCEPTION;
            }
        }
    }

    int shift = sp->is_wide_char;
    uint8_t *str_buf = str8(sp);
    int full_unicode = (re_flags & (LRE_FLAG_UNICODE | LRE_FLAG_UNICODE_SETS)) != 0;
    int64_t last_index = 0;
    JSValue A = JS_NULL;
    JSObject *ap = NULL;
    uint32_t lengthA = 0;

    for (;;) {
        if (last_index > sp->len)
            break;
        int rc = qjs_lre_exec(ctx, capture, re_bytecode, bc_len,
                              str_buf, (int)last_index, sp->len, shift);
        if (rc != 1) {
            if (unlikely(rc < 0)) {
                qjs_throw_lre_error(ctx, rc);
                goto fail;
            }
            break;
        }
        int start = (int)((capture[0] - str_buf) >> shift);
        int end = (int)((capture[1] - str_buf) >> shift);
        if (JS_IsNull(A)) {
            A = JS_NewArray(ctx);
            if (unlikely(JS_IsException(A)))
                goto fail;
            ap = JS_VALUE_GET_OBJ(A);
        }
        JSValue sub = js_sub_string(ctx, sp, start, end);
        if (unlikely(JS_IsException(sub)))
            goto fail;
        if (unlikely(qjs_fast_array_push(ctx, ap, &lengthA, sub) < 0))
            goto fail;
        if (end == start) {
            last_index = string_advance_index(sp, end, full_unicode);
        } else {
            last_index = end;
        }
    }

    if (ap)
        ap->prop[0].u.value = js_uint32(lengthA);
    JS_FreeValue(ctx, str);
    if (capture != capture_buf)
        js_free(ctx, capture);
    return A;

fail:
    JS_FreeValue(ctx, A);
    JS_FreeValue(ctx, str);
    if (capture != capture_buf)
        js_free(ctx, capture);
    return JS_EXCEPTION;
}
