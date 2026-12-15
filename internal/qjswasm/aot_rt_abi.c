/*
 * AOT v2 runtime support compiled as part of quickjs.c so that struct offsets,
 * bitfields, and internal QuickJS slow paths stay in sync without bloating
 * patches/quickjs.patch.
 */

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#if defined(__GNUC__) || defined(__clang__)
#define QJS_AOT_EXPORT __attribute__((visibility("default")))
#else
#define QJS_AOT_EXPORT
#endif

typedef JSValue (*JSAOTFunc)(
    JSContext *ctx,
    JSValueConst func_obj,
    JSValueConst this_val,
    int32_t argc,
    JSValueConst *argv,
    void *ic_data);

/*
 * Per-site 4-way polymorphic inline cache (64 bytes = 4 x 16-byte entries,
 * fitting in a single cache line).
 * Entry layout:
 *   +0  shape_id    : 0 = empty, 0xFFFFFFFF = megamorphic, 1..0xFFFFFFFE = valid
 *                     (or global_var_obj shape_id for global IC)
 *   +4  slot_offset : byte offset into holder->prop (prop_idx * sizeof(JSProperty))
 *   +8  proto_epoch : JSRuntime.proto_epoch at fill (0 for own data overwrite;
 *                     global_obj shape_id for global_obj IC)
 *   +12 holder_ptr  : 0 for own data overwrite / global_obj IC;
 *                     1 for global_var_obj IC;
 *                     JSObject* of prototype holder for get_field proto IC;
 *                     JSShape* of new shape for put_field transition IC
 */
typedef struct QJSAOTPropICEntry {
    uint32_t shape_id;
    uint32_t slot_offset;
    uint32_t proto_epoch;
    uint32_t holder_ptr;
} QJSAOTPropICEntry;

#define QJS_AOT_IC_WAYS 4

typedef struct QJSAOTPropIC {
    QJSAOTPropICEntry e[QJS_AOT_IC_WAYS];
} QJSAOTPropIC;

#define QJS_AOT_IC_MEGAMORPHIC  0xFFFFFFFFu
#define QJS_AOT_IC_STRING_SHAPE 0xFFFFFFFEu
#define QJS_AOT_PROP_IC_SIZE    ((uint32_t)sizeof(QJSAOTPropIC))

static void qjs_clear_ctor_cache(void);

static void qjs_clear_mega_cache(JSRuntime *rt);
static void qjs_spec_cells_reset(JSRuntime *rt);
static void qjs_spec_targets_reset(JSRuntime *rt);
static void qjs_spec_mark_target(JSFunctionBytecode *b);

static void qjs_invalidate_all_aot_ics(JSRuntime *rt)
{
    qjs_clear_ctor_cache();
    qjs_clear_mega_cache(rt);
    qjs_spec_cells_reset(rt);
    struct list_head *el;
    list_for_each(el, &rt->gc_obj_list) {
        JSGCObjectHeader *p = list_entry(el, JSGCObjectHeader, link);
        if (JS_GC_TYPE(p) == JS_GC_OBJ_TYPE_FUNCTION_BYTECODE) {
            JSFunctionBytecode *b = (JSFunctionBytecode *)p;
            if (b->aot_ic && b->aot_ic_count > 0) {
                memset(b->aot_ic, 0,
                       (size_t)b->aot_ic_count * sizeof(QJSAOTPropIC));
            }
        }
    }
}

/*
 * Freed-layout shape_id cache: maps the exact layout (proto pointer, property
 * atoms and flags, in order) of recently freed hashed JSShapes back to the
 * shape_id they had, so a layout that dies and is rebuilt gets its old
 * shape_id again instead of a fresh one.
 *
 * Without it every short-lived object graph (a parser's State, Token and Node
 * objects, rebuilt for every input) gets new shape_ids each time it is
 * rebuilt, and each AOT IC site sees one more shape per rebuild: after four
 * rebuilds a monomorphic site goes megamorphic for good. Sites with more
 * properties than a small cache can hold are exactly the hot ones (class
 * instances with dozens of fields), so the cache holds layouts of up to
 * QJS_SHAPE_ID_CACHE_MAX_PROPS properties, compared in full.
 *
 * Safety: a shape_id is reused only for a layout identical to the one it was
 * first given to, so "shape_id -> layout" stays a function over the whole
 * life of the runtime, which is what every IC entry and Tier 1.5 guard keyed
 * by shape_id relies on.
 *   - Atoms: each cached entry holds a reference to its non-constant atoms,
 *     so an atom index in a cached layout cannot be freed and reused for a
 *     different name while the entry exists. Layouts with symbol atoms are
 *     not cached (holding a symbol would keep it alive past its last use).
 *   - Prototype: the proto pointer is not referenced; when a prototype object
 *     is freed every entry naming it is dropped (qjs_invalidate_shape_id_proto),
 *     before the address can be reused.
 */
#define QJS_SHAPE_ID_CACHE_SETS      1024u
#define QJS_SHAPE_ID_CACHE_WAYS      4u
#define QJS_SHAPE_ID_CACHE_TOTAL     (QJS_SHAPE_ID_CACHE_SETS * QJS_SHAPE_ID_CACHE_WAYS)
#define QJS_SHAPE_ID_CACHE_MAX_PROPS 128u
#define QJS_SHAPE_ID_PROTO_FILTER_BITS 1024u
#define QJS_SHAPE_ID_HINT_BITS       12u
_Static_assert(QJS_SHAPE_ID_CACHE_TOTAL == (1u << QJS_SHAPE_ID_HINT_BITS) &&
               QJS_SHAPE_ID_CACHE_TOTAL <= 65536u,
               "by_id holds a uint16_t index per entry");

typedef struct QJSShapeIDCacheEntry {
    uint32_t shape_id;   /* 0 = empty */
    uint32_t hash;
    uint32_t proto;
    uint16_t prop_count;
    uint16_t props_cap;
    uint32_t stamp;      /* last insert or hit, for LRU replacement */
    uint32_t *props;     /* prop_count atoms, then prop_count flag bytes */
} QJSShapeIDCacheEntry;

typedef struct QJSMegaCacheEntry QJSMegaCacheEntry;

/* Per-runtime AOT caches, hung off rt->aot_shape_id_cache and allocated on
 * first use. */
typedef struct QJSShapeIDCache {
    QJSMegaCacheEntry *mega; /* megamorphic property cache, see below */
    uint32_t clock;
    uint32_t live;       /* entries with shape_id != 0 */
    /* Bloom filter of the proto pointers of live entries, so freeing a
     * prototype that no entry names skips the scan. Rebuilt by each scan. */
    uint32_t proto_filter[QJS_SHAPE_ID_PROTO_FILTER_BITS / 32];
    /* Hint: index in e[] of an entry recently inserted or hit under a
     * shape_id hashing here (qjs_shape_id_hint). Only a hint: the entry is
     * checked on use. */
    uint16_t by_id[QJS_SHAPE_ID_CACHE_TOTAL];
    JSShape *shapes[256];
    QJSShapeIDCacheEntry e[QJS_SHAPE_ID_CACHE_TOTAL];
} QJSShapeIDCache;


/* Keep short-lived constructor prefixes and literal layouts in QuickJS's
 * shape table. Sharing forces copy-on-write on the next append. Release
 * every reference before cycle detection, including at runtime teardown,
 * so neither prototype graphs nor their cycles become permanent roots. */
static void qjs_drop_shapes(JSRuntime *rt)
{
    QJSShapeIDCache *c = rt->aot_shape_id_cache;
    if (!c)
        return;
    for (size_t i = 0; i < countof(c->shapes); i++) {
        JSShape *sh = c->shapes[i];
        c->shapes[i] = NULL;
        js_free_shape_null(rt, sh);
    }
}

static inline uint32_t qjs_shape_id_proto_bit(uint32_t proto)
{
    return ((proto >> 4) * 2654435761u) >> (32 - 10);
}

static inline uint16_t *qjs_shape_id_hint(QJSShapeIDCache *c, uint32_t shape_id)
{
    return &c->by_id[(shape_id * 2654435761u) >> (32 - QJS_SHAPE_ID_HINT_BITS)];
}

/* Returns the cached entry for shape_id if the by_id hint names one, else
 * NULL. Each shape_id is cached under one layout only, the layout it names
 * (see above), so an entry carrying shape_id is the entry for its layout. */
static inline QJSShapeIDCacheEntry *qjs_shape_id_find_by_id(QJSShapeIDCache *c,
                                                           uint32_t shape_id)
{
    QJSShapeIDCacheEntry *e = &c->e[*qjs_shape_id_hint(c, shape_id)];
    return e->shape_id == shape_id ? e : NULL;
}

static inline uint8_t *qjs_shape_id_entry_flags(QJSShapeIDCacheEntry *e)
{
    return (uint8_t *)(e->props + e->prop_count);
}

/* Drops e, releasing its atom references. Keeps its props buffer for reuse. */
static void qjs_shape_id_entry_drop(JSRuntime *rt, QJSShapeIDCache *c,
                                    QJSShapeIDCacheEntry *e)
{
    if (e->shape_id == 0)
        return;
    for (uint32_t k = 0; k < e->prop_count; k++)
        JS_FreeAtomRT(rt, e->props[k]);
    e->shape_id = 0;
    e->prop_count = 0;
    c->live--;
}

static QJSShapeIDCache *qjs_aot_rt_cache(JSRuntime *rt)
{
    QJSShapeIDCache *c = (QJSShapeIDCache *)rt->aot_shape_id_cache;
    if (!c) {
        c = (QJSShapeIDCache *)calloc(1, sizeof(QJSShapeIDCache));
        rt->aot_shape_id_cache = c;
    }
    return c;
}

static void qjs_clear_mega_cache(JSRuntime *rt);

static void qjs_clear_shape_id_cache(JSRuntime *rt)
{
    QJSShapeIDCache *c = rt ? (QJSShapeIDCache *)rt->aot_shape_id_cache : NULL;
    if (!c)
        return;
    qjs_clear_mega_cache(rt);
    for (uint32_t i = 0; i < QJS_SHAPE_ID_CACHE_TOTAL; i++)
        qjs_shape_id_entry_drop(rt, c, &c->e[i]);
    memset(c->proto_filter, 0, sizeof(c->proto_filter));
}

static void qjs_free_shape_id_cache(JSRuntime *rt)
{
    qjs_clear_ctor_cache();
    QJSShapeIDCache *c = rt ? (QJSShapeIDCache *)rt->aot_shape_id_cache : NULL;
    if (!c)
        return;
    qjs_clear_shape_id_cache(rt);
    for (uint32_t i = 0; i < QJS_SHAPE_ID_CACHE_TOTAL; i++)
        free(c->e[i].props);
    free(c->mega);
    free(c);
    rt->aot_shape_id_cache = NULL;
}

static void qjs_invalidate_shape_id_proto(JSRuntime *rt, JSObject *proto)
{
    QJSShapeIDCache *c = rt ? (QJSShapeIDCache *)rt->aot_shape_id_cache : NULL;
    if (!c || !proto || c->live == 0)
        return;
    uint32_t ptr = (uint32_t)(uintptr_t)proto;
    uint32_t bit = qjs_shape_id_proto_bit(ptr);
    if (!(c->proto_filter[bit >> 5] & (1u << (bit & 31))))
        return;
    memset(c->proto_filter, 0, sizeof(c->proto_filter));
    for (uint32_t i = 0; i < QJS_SHAPE_ID_CACHE_TOTAL; i++) {
        QJSShapeIDCacheEntry *e = &c->e[i];
        if (e->shape_id == 0)
            continue;
        if (e->proto == ptr) {
            qjs_shape_id_entry_drop(rt, c, e);
        } else {
            uint32_t b = qjs_shape_id_proto_bit(e->proto);
            c->proto_filter[b >> 5] |= 1u << (b & 31);
        }
    }
}

/* Cached entries hold references to their non-constant atoms and never
 * contain symbols, so no cached layout can name a freed atom. */
static void qjs_invalidate_shape_id_atom(JSRuntime *rt, uint32_t atom)
{
    (void)rt;
    (void)atom;
}

static bool qjs_shape_id_props_cacheable(JSRuntime *rt,
                                         const JSShapeProperty *pr, uint32_t n)
{
    if (n > QJS_SHAPE_ID_CACHE_MAX_PROPS)
        return false;
    for (uint32_t k = 0; k < n; k++) {
        JSAtom a = pr[k].atom;
        if (!__JS_AtomIsConst(a) &&
            rt->atom_array[a]->atom_type == JS_ATOM_TYPE_SYMBOL)
            return false;
    }
    return true;
}

static inline void qjs_keep_shape(JSRuntime *rt, JSShape *sh)
{
    QJSShapeIDCache *c = rt->aot_shape_id_cache;
    if (!c || !sh->is_hashed || sh->prop_count > QJS_INLINE_PROP_MAX ||
        !qjs_shape_id_props_cacheable(rt, get_shape_prop(sh), sh->prop_count))
        return;
    JSShape **slot = &c->shapes[sh->hash & (countof(c->shapes) - 1)];
    JSShape *old = *slot;
    if (old != sh) {
        *slot = js_dup_shape(sh);
        js_free_shape_null(rt, old);
    }
}

static bool qjs_shape_id_entry_matches(const QJSShapeIDCacheEntry *e,
                                       uint32_t hash, uint32_t proto,
                                       const JSShapeProperty *pr, uint32_t n)
{
    if (e->shape_id == 0 || e->hash != hash || e->proto != proto ||
        e->prop_count != n)
        return false;
    const uint8_t *flags = (const uint8_t *)(e->props + e->prop_count);
    for (uint32_t k = 0; k < n; k++) {
        if (e->props[k] != pr[k].atom || flags[k] != pr[k].flags)
            return false;
    }
    return true;
}

/* Records that shape_id names the hashed layout (proto, pr[0..n-1]) whose
 * shape hash is hash. The caller guarantees that it does. */
static void qjs_shape_id_cache_insert(JSRuntime *rt, uint32_t shape_id,
                                      uint32_t hash, JSObject *proto_obj,
                                      const JSShapeProperty *pr, uint32_t n)
{
    if (!rt || rt->in_free || shape_id == 0 || rt->next_shape_id >= 0xFFFFFFFEu)
        return;
    QJSShapeIDCache *c = qjs_aot_rt_cache(rt);
    if (!c)
        return;
    QJSShapeIDCacheEntry *hit = qjs_shape_id_find_by_id(c, shape_id);
    if (hit) {
        hit->stamp = ++c->clock;
        return;
    }
    if (n > QJS_SHAPE_ID_CACHE_MAX_PROPS)
        return;
    uint32_t proto = (uint32_t)(uintptr_t)proto_obj;
    QJSShapeIDCacheEntry *set =
        &c->e[(hash & (QJS_SHAPE_ID_CACHE_SETS - 1u)) * QJS_SHAPE_ID_CACHE_WAYS];
    QJSShapeIDCacheEntry *victim = NULL;
    for (uint32_t w = 0; w < QJS_SHAPE_ID_CACHE_WAYS; w++) {
        QJSShapeIDCacheEntry *e = &set[w];
        if (e->shape_id == shape_id ||
            qjs_shape_id_entry_matches(e, hash, proto, pr, n)) {
            /* Already cached (under this or another id of the same layout):
             * either id is valid for the layout, keep the entry. */
            e->stamp = ++c->clock;
            *qjs_shape_id_hint(c, e->shape_id) = (uint16_t)(e - c->e);
            return;
        }
        if (!victim || (victim->shape_id != 0 &&
                        (e->shape_id == 0 || e->stamp < victim->stamp)))
            victim = e;
    }
    if (!qjs_shape_id_props_cacheable(rt, pr, n))
        return;
    qjs_shape_id_entry_drop(rt, c, victim);
    uint32_t words = (n * 5 + 3) / 4; /* n atoms, then n flag bytes */
    if (words == 0)
        words = 1;
    if (victim->props_cap < words) {
        uint32_t *buf = (uint32_t *)realloc(victim->props, (size_t)words * 4);
        if (!buf)
            return;
        victim->props = buf;
        victim->props_cap = (uint16_t)words;
    }
    victim->prop_count = (uint16_t)n;
    uint8_t *flags = qjs_shape_id_entry_flags(victim);
    for (uint32_t k = 0; k < n; k++) {
        victim->props[k] = JS_DupAtomRT(rt, pr[k].atom);
        flags[k] = (uint8_t)pr[k].flags;
    }
    victim->hash = hash;
    victim->proto = proto;
    victim->shape_id = shape_id;
    victim->stamp = ++c->clock;
    *qjs_shape_id_hint(c, shape_id) = (uint16_t)(victim - c->e);
    c->live++;
    uint32_t b = qjs_shape_id_proto_bit(proto);
    c->proto_filter[b >> 5] |= 1u << (b & 31);
}

static void qjs_cache_freed_shape_id(JSRuntime *rt, const JSShape *sh)
{
    if (!sh || !sh->is_hashed || sh->deleted_prop_count != 0)
        return;
    qjs_shape_id_cache_insert(rt, sh->shape_id, sh->hash, sh->proto,
                              get_shape_prop((JSShape *)sh),
                              (uint32_t)sh->prop_count);
}

/*
 * add_shape_property() has just appended a property to the hashed shape sh,
 * which still carries the shape_id of the layout it had before (its first
 * prop_count - 1 properties): either sh was that shape, changed in place
 * because only one object used it, or a fresh clone of it. That layout no
 * longer exists in sh, so record its id like a freed shape's: an object
 * built one property at a time (a constructor's this.a = ...; this.b = ...)
 * then gets the same shape_id at every step when it is built again.
 */
static void qjs_retire_prefix_shape_id(JSRuntime *rt, const JSShape *sh)
{
    uint32_t n = (uint32_t)sh->prop_count - 1;
    if (!sh->is_hashed || sh->deleted_prop_count != 0 || sh->shape_id == 0 ||
        n > QJS_SHAPE_ID_CACHE_MAX_PROPS)
        return;
    QJSShapeIDCache *c = (QJSShapeIDCache *)rt->aot_shape_id_cache;
    if (c) {
        /* Usually cached already: the shape got its id from the cache when
         * it had that layout. Skip recomputing the prefix hash. */
        QJSShapeIDCacheEntry *hit = qjs_shape_id_find_by_id(c, sh->shape_id);
        if (hit) {
            hit->stamp = ++c->clock;
            return;
        }
    }
    const JSShapeProperty *pr = get_shape_prop((JSShape *)sh);
    uint32_t h = shape_initial_hash(sh->proto);
    for (uint32_t k = 0; k < n; k++)
        h = shape_hash(rt, h, pr[k].atom, pr[k].flags);
    qjs_shape_id_cache_insert(rt, sh->shape_id, h, sh->proto, pr, n);
}

static uint32_t qjs_lookup_cached_shape_id(JSRuntime *rt, const JSShape *sh)
{
    QJSShapeIDCache *c = rt ? (QJSShapeIDCache *)rt->aot_shape_id_cache : NULL;
    if (!c || !sh || c->live == 0 || !sh->is_hashed ||
        sh->deleted_prop_count != 0 ||
        (uint32_t)sh->prop_count > QJS_SHAPE_ID_CACHE_MAX_PROPS)
        return 0;
    uint32_t proto = (uint32_t)(uintptr_t)sh->proto;
    const JSShapeProperty *pr = get_shape_prop((JSShape *)sh);
    QJSShapeIDCacheEntry *set =
        &c->e[(sh->hash & (QJS_SHAPE_ID_CACHE_SETS - 1u)) * QJS_SHAPE_ID_CACHE_WAYS];
    for (uint32_t w = 0; w < QJS_SHAPE_ID_CACHE_WAYS; w++) {
        QJSShapeIDCacheEntry *e = &set[w];
        if (qjs_shape_id_entry_matches(e, sh->hash, proto, pr,
                                       (uint32_t)sh->prop_count)) {
            e->stamp = ++c->clock;
            *qjs_shape_id_hint(c, e->shape_id) = (uint16_t)(e - c->e);
            return e->shape_id;
        }
    }
    return 0;
}

static uint32_t qjs_next_shape_id(JSRuntime *rt)
{
    if (unlikely(rt->next_shape_id >= 0xFFFFFFFEu)) {
        if (rt->next_shape_id == 0xFFFFFFFEu) {
            /* Exhausted: invalidate all ICs once and pin at 0xFFFFFFFF so
             * new shapes get shape_id = 0 (uncacheable, ABA-free). */
            rt->next_shape_id = 0xFFFFFFFFu;
            qjs_clear_shape_id_cache(rt);
            qjs_invalidate_all_aot_ics(rt);
        }
        return 0;
    }
    return ++rt->next_shape_id;
}

/*
 * Returns the shape_id of another live hashed shape with the same layout as
 * the hashed shape sh, or 0. QuickJS grows the shape of an object that is its
 * only user in place, so objects built one property at a time (constructors,
 * object literals) each get their own JSShape even when their layouts are
 * identical; giving all of them the same shape_id keeps IC sites that see
 * several such objects monomorphic. Two live shapes sharing a shape_id is
 * fine: a shape_id names a layout, not a JSShape.
 */
static uint32_t qjs_live_twin_shape_id(JSRuntime *rt, const JSShape *sh)
{
    if (!sh->is_hashed || sh->deleted_prop_count != 0)
        return 0;
    uint32_t n = (uint32_t)sh->prop_count;
    const JSShapeProperty *pr = get_shape_prop((JSShape *)sh);
    uint32_t h1 = get_shape_hash(sh->hash, rt->shape_hash_bits);
    for (JSShape *s = rt->shape_hash[h1]; s != NULL; s = s->shape_hash_next) {
        if (s == sh || s->hash != sh->hash || s->proto != sh->proto ||
            (uint32_t)s->prop_count != n || s->deleted_prop_count != 0 ||
            s->shape_id == 0)
            continue;
        const JSShapeProperty *pr1 = get_shape_prop(s);
        uint32_t k;
        for (k = 0; k < n; k++) {
            if (pr1[k].atom != pr[k].atom || pr1[k].flags != pr[k].flags)
                break;
        }
        if (k == n)
            return s->shape_id;
    }
    return 0;
}

/* Called by js_new_shape2() for a new empty hashed shape (prop_count 0, its
 * shape_id not yet set) and by add_shape_property() after appending a
 * property to sh (prop_count >= 1, shape_id still that of the shorter
 * layout). sh is already linked in the shape hash table if hashed. */
static uint32_t qjs_assign_shape_id(JSRuntime *rt, const JSShape *sh)
{
    if (sh->prop_count > 0)
        qjs_retire_prefix_shape_id(rt, sh);
    uint32_t id = qjs_lookup_cached_shape_id(rt, sh);
    if (id == 0)
        id = qjs_live_twin_shape_id(rt, sh);
    if (id != 0)
        return id;
    return qjs_next_shape_id(rt);
}

static void qjs_bump_proto_epoch(JSRuntime *rt)
{
    if (unlikely(rt->proto_epoch >= 0xFFFFFFFEu)) {
        qjs_invalidate_all_aot_ics(rt);
        rt->proto_epoch = 1;
        return;
    }
    ++rt->proto_epoch;
}

static void qjs_aot_ic_fill(QJSAOTPropIC *ic, uint32_t shape_id,
                            uint32_t slot_offset, uint32_t proto_epoch,
                            uint32_t holder_ptr)
{
    if (!ic || shape_id == 0 || shape_id == QJS_AOT_IC_MEGAMORPHIC)
        return;
    if (ic->e[0].shape_id == QJS_AOT_IC_MEGAMORPHIC)
        return;
    for (int i = 0; i < QJS_AOT_IC_WAYS; i++) {
        if (ic->e[i].shape_id == 0) {
            ic->e[i].shape_id = shape_id;
            ic->e[i].slot_offset = slot_offset;
            ic->e[i].proto_epoch = proto_epoch;
            ic->e[i].holder_ptr = holder_ptr;
            return;
        }
        if (ic->e[i].shape_id == shape_id) {
            ic->e[i].slot_offset = slot_offset;
            if (holder_ptr == 0 && ic->e[i].holder_ptr == 0)
                ic->e[i].proto_epoch |= proto_epoch;
            else
                ic->e[i].proto_epoch = proto_epoch;
            ic->e[i].holder_ptr = holder_ptr;
            return;
        }
    }
    for (int i = 0; i < QJS_AOT_IC_WAYS; i++)
        ic->e[i].shape_id = QJS_AOT_IC_MEGAMORPHIC;
}

static inline bool qjs_ic_obj_allows_atom(const JSObject *p, JSAtom atom)
{
    if (likely(!p->is_exotic))
        return true;
    return (p->class_id == JS_CLASS_ARRAY || p->class_id == JS_CLASS_STRING) &&
           !__JS_AtomIsTaggedInt(atom);
}

/*
 * Proto-hit validity. A cached prototype lookup (an IC entry or megamorphic
 * cache entry with holder_ptr != 0) was filled with the rt->proto_epoch of
 * that moment and stays valid while the epoch is unchanged: every change to
 * a prototype object (property added or reconfigured, prototype set, object
 * freed) bumps it. The inline IC check that aot/internal/baseline/ic.go
 * emits performs the same comparison; keep the two in step.
 */
static inline uint32_t qjs_aot_proto_fill_epoch(JSRuntime *rt)
{
    if (unlikely(rt->proto_epoch == 0))
        rt->proto_epoch = 1;
    return rt->proto_epoch;
}

static inline bool qjs_aot_proto_entry_valid(JSRuntime *rt, uint32_t epoch)
{
    return epoch == rt->proto_epoch;
}

/*
 * Megamorphic property cache: a per-runtime, direct-mapped table keyed by
 * (receiver shape_id, atom) holding where a named property that is not an
 * own property of the receiver was found: on a prototype (data or getter),
 * or nowhere. qjs_rt_get_field_ic consults it after the receiver's own
 * lookup fails and before it walks the prototype chain. It serves what the
 * per-site 4-way IC cannot: prototype lookups at sites that saw more than 4
 * shapes (megamorphic), inherited getters, and absent properties.
 *
 * Validity of an entry for a receiver whose shape_id matches: the
 * receiver's own properties and prototype are fixed by its shape_id, which
 * names one layout for the whole life of the runtime (qjs_assign_shape_id);
 * the rest of the chain, and the holder's slot, are fixed while
 * qjs_aot_proto_entry_valid holds, the check the per-site IC applies to its
 * prototype entries. Values (and getters) are read live from the holder's
 * slot. The receiver must pass qjs_ic_obj_allows_atom at lookup, because a
 * shape_id does not name the object's class. An entry holds a reference to
 * its atom, so the atom index cannot be freed and reused for another name
 * while the entry exists; lookups of non-constant symbols are not cached
 * (holding a symbol would keep it alive past its last use, which WeakRef
 * can observe). Entries are dropped wholesale when the shape_id space or
 * proto_epoch wraps (qjs_invalidate_all_aot_ics).
 */
#define QJS_MEGA_CACHE_BITS    12u
#define QJS_MEGA_CACHE_SIZE    (1u << QJS_MEGA_CACHE_BITS)
#define QJS_MEGA_HOLDER_ABSENT 1u

struct QJSMegaCacheEntry {
    uint32_t shape_id;    /* receiver shape_id; 0 = empty */
    uint32_t atom;
    uint32_t slot_offset; /* byte offset into holder->prop */
    uint32_t holder_ptr;  /* ABSENT, or the prototype JSObject* */
    uint32_t proto_epoch; /* rt->proto_epoch when filled */
    uint32_t flags;       /* JSShapeProperty flags (0 when ABSENT) */
};

static void qjs_clear_mega_cache(JSRuntime *rt)
{
    QJSShapeIDCache *c = rt ? (QJSShapeIDCache *)rt->aot_shape_id_cache : NULL;
    if (!c || !c->mega)
        return;
    for (uint32_t i = 0; i < QJS_MEGA_CACHE_SIZE; i++) {
        QJSMegaCacheEntry *e = &c->mega[i];
        if (e->shape_id != 0)
            JS_FreeAtomRT(rt, e->atom);
    }
    memset(c->mega, 0, QJS_MEGA_CACHE_SIZE * sizeof(QJSMegaCacheEntry));
}

static inline QJSMegaCacheEntry *qjs_mega_slot(QJSMegaCacheEntry *tab,
                                                uint32_t shape_id, JSAtom atom)
{
    uint32_t h = (shape_id * 0x9E3779B1u) ^ ((uint32_t)atom * 0x85EBCA77u);
    return &tab[h >> (32u - QJS_MEGA_CACHE_BITS)];
}

/* Returns the entry for (shape_id, atom) or NULL. shape_id != 0. */
static inline const QJSMegaCacheEntry *qjs_mega_find(JSRuntime *rt,
                                                     uint32_t shape_id,
                                                     JSAtom atom)
{
    QJSShapeIDCache *c = (QJSShapeIDCache *)rt->aot_shape_id_cache;
    if (!c || !c->mega)
        return NULL;
    const QJSMegaCacheEntry *e = qjs_mega_slot(c->mega, shape_id, atom);
    if (e->shape_id != shape_id || e->atom != atom)
        return NULL;
    if (!qjs_aot_proto_entry_valid(rt, e->proto_epoch))
        return NULL;
    return e;
}

static void qjs_mega_insert(JSRuntime *rt, uint32_t shape_id, JSAtom atom,
                            uint32_t slot_offset, uint32_t holder_ptr,
                            uint32_t flags)
{
    if (shape_id == 0 || shape_id == QJS_AOT_IC_MEGAMORPHIC ||
        shape_id == QJS_AOT_IC_STRING_SHAPE || rt->in_free)
        return;
    if (!__JS_AtomIsConst(atom) &&
        rt->atom_array[atom]->atom_type == JS_ATOM_TYPE_SYMBOL)
        return;
    QJSShapeIDCache *c = qjs_aot_rt_cache(rt);
    if (!c)
        return;
    if (!c->mega) {
        c->mega = (QJSMegaCacheEntry *)calloc(QJS_MEGA_CACHE_SIZE,
                                              sizeof(QJSMegaCacheEntry));
        if (!c->mega)
            return;
    }
    QJSMegaCacheEntry *e = qjs_mega_slot(c->mega, shape_id, atom);
    JSAtom old_atom = e->atom;
    bool had_atom = e->shape_id != 0;
    e->shape_id = shape_id;
    e->atom = JS_DupAtomRT(rt, atom);
    if (had_atom)
        JS_FreeAtomRT(rt, old_atom);
    e->slot_offset = slot_offset;
    e->holder_ptr = holder_ptr;
    e->proto_epoch = qjs_aot_proto_fill_epoch(rt);
    e->flags = flags;
}

/* The frame of the innermost qjs_aot_dispatch call in progress: a compiled
   activation whose frame this is was entered by dispatch, so it can deopt by
   returning QJS_AOT_DEOPT_SENTINEL to the JS_CallInternal that called
   dispatch (aot_rt_deopt.c). */
static JSStackFrame *qjs_aot_dispatch_frame;

/* Dispatches a bytecode function with aot_slot != 0 via Wasm call_indirect.
 * Returns the call's result, JS_UNINITIALIZED if the compiled code declined
 * the call, or QJS_AOT_DEOPT_SENTINEL if it deopted with its state in
 * qjs_deopt_pending. */
static JSValue qjs_aot_dispatch(JSFunctionBytecode *b, JSValueConst func_obj,
                                JSValueConst this_obj, JSValueConst new_target,
                                int argc, JSValueConst *argv, int flags)
{
    JSContext *ctx = b->realm;
    JSRuntime *rt = ctx->rt;
    JSStackFrame sf;
    JSValue prev_nt, ret;
    JSStackFrame *prev_dispatch;
    JSVarRef **vr = NULL;
    uint16_t vr_count = b->var_ref_count;
    size_t alloca_size = sizeof(JSVarRef *) * vr_count;

    if (js_check_stack_overflow(rt, alloca_size))
        return JS_ThrowStackOverflow(ctx);

    if (unlikely(vr_count > 0)) {
        vr = (JSVarRef **)alloca(alloca_size);
        memset(vr, 0, alloca_size);
    }

    sf.prev_frame = rt->current_stack_frame;
    sf.cur_func = unsafe_unconst(func_obj);
    sf.arg_buf = (JSValue *)argv;
    sf.var_buf = NULL;
    sf.var_refs = vr;
    sf.cur_pc = (b->byte_code_buf && b->byte_code_len > 0)
                    ? b->byte_code_buf + 1
                    : NULL;
    sf.var_ref_count = vr_count;
    sf.arg_count = (uint16_t)argc;
    sf.is_strict_mode = b->is_strict_mode;
    sf.is_constructor = (flags & JS_CALL_FLAG_CONSTRUCTOR) != 0;
    sf.cur_sp = NULL;
    sf.cur_gc_obj = NULL;
    rt->current_stack_frame = &sf;

    prev_nt = rt->aot_cur_new_target;
    rt->aot_cur_new_target = unsafe_unconst(new_target);

    prev_dispatch = qjs_aot_dispatch_frame;
    qjs_aot_dispatch_frame = &sf;
    ret = ((JSAOTFunc)(uintptr_t)b->aot_slot)(
        ctx, func_obj, this_obj, argc, argv, b->aot_ic);
    qjs_aot_dispatch_frame = prev_dispatch;

    rt->aot_cur_new_target = prev_nt;

    if (unlikely(JS_IsException(ret))) {
        if (needs_backtrace(rt->current_exception) ||
            JS_IsUndefined(ctx->error_back_trace)) {
            build_backtrace(ctx, rt->current_exception, JS_UNDEFINED,
                            NULL, 0, 0, 0);
        }
    }
    if (unlikely(vr_count > 0)) {
        for (uint16_t i = 0; i < vr_count; i++) {
            if (vr[i])
                free_var_ref(rt, vr[i]);
        }
    }
    rt->current_stack_frame = sf.prev_frame;
    return ret;
}

/* --- Dynamic ABI layout discovery (QJS_GetABIOffsets) --- */

#include "aot_abi_enum.h"

static void qjs_find_set_bit(const void *buf, size_t len,
                             uint32_t *byte_off, uint32_t *bit_mask)
{
    const uint8_t *bytes = (const uint8_t *)buf;
    for (size_t i = 0; i < len; i++) {
        if (bytes[i] != 0) {
            *byte_off = (uint32_t)i;
            *bit_mask = (uint32_t)bytes[i];
            return;
        }
    }
    *byte_off = 0;
    *bit_mask = 0;
}

static uint64_t qjs_abi_fnv1a(const uint32_t *fields, uint32_t count)
{
    uint64_t h = 0xcbf29ce484222325ULL;
    for (uint32_t i = 0; i < count; i++) {
        if (i == QJS_ABI_HASH_LO || i == QJS_ABI_HASH_HI)
            continue;
        uint32_t v = fields[i];
        for (int b = 0; b < 4; b++) {
            h ^= (uint64_t)((v >> (b * 8)) & 0xffu);
            h *= 0x100000001b3ULL;
        }
    }
    return h;
}

QJS_AOT_EXPORT uint32_t QJS_GetABIOffsets(uint32_t *out, uint32_t cap)
{
    uint32_t f[QJS_ABI_NUM_FIELDS];
    JSObject obj_probe;
    JSContext ctx_probe;
    JSStackFrame sf_probe;
    JSFunctionBytecode bc_probe;
    JSString str_probe;
    uint32_t fast_array_off = 0, fast_array_mask = 0;
    uint32_t extensible_off = 0, extensible_mask = 0;
    uint32_t is_exotic_off = 0, is_exotic_mask = 0;
    uint32_t is_proto_off = 0, is_proto_mask = 0;
    uint32_t std_arr_proto_off = 0, std_arr_proto_mask = 0;
    uint32_t sf_is_ctor_off = 0, sf_is_ctor_mask = 0;
    uint32_t sf_is_strict_off = 0, sf_is_strict_mask = 0;
    uint32_t bc_is_strict_off = 0, bc_is_strict_mask = 0;
    uint32_t str_len_off = 0, str_len_shift = 0, str_len_mask = 0;
    uint32_t str_atom_type_off = 0, str_atom_type_mask = 0, str_atom_type_string = 0;
    uint32_t str_is_wide_off = 0, str_is_wide_mask = 0;
    uint32_t str_kind_off = 0, str_kind_mask = 0;
    uint32_t num_elems_off = 0, num_elems_mask = 0;

    if (!out || cap == 0)
        return QJS_ABI_NUM_FIELDS;

    memset(&obj_probe, 0, sizeof(obj_probe));
    obj_probe.fast_array = 1;
    qjs_find_set_bit(&obj_probe, sizeof(obj_probe), &fast_array_off, &fast_array_mask);

    memset(&obj_probe, 0, sizeof(obj_probe));
    obj_probe.aot_num_elems = 1;
    qjs_find_set_bit(&obj_probe, sizeof(obj_probe), &num_elems_off, &num_elems_mask);

    memset(&obj_probe, 0, sizeof(obj_probe));
    obj_probe.extensible = 1;
    qjs_find_set_bit(&obj_probe, sizeof(obj_probe), &extensible_off, &extensible_mask);

    memset(&obj_probe, 0, sizeof(obj_probe));
    obj_probe.is_exotic = 1;
    qjs_find_set_bit(&obj_probe, sizeof(obj_probe), &is_exotic_off, &is_exotic_mask);

    memset(&obj_probe, 0, sizeof(obj_probe));
    obj_probe.is_prototype = 1;
    qjs_find_set_bit(&obj_probe, sizeof(obj_probe), &is_proto_off, &is_proto_mask);

    memset(&ctx_probe, 0, sizeof(ctx_probe));
    ctx_probe.std_array_prototype = 1;
    qjs_find_set_bit(&ctx_probe, sizeof(ctx_probe), &std_arr_proto_off, &std_arr_proto_mask);

    memset(&sf_probe, 0, sizeof(sf_probe));
    sf_probe.is_constructor = true;
    qjs_find_set_bit(&sf_probe, sizeof(sf_probe), &sf_is_ctor_off, &sf_is_ctor_mask);

    memset(&sf_probe, 0, sizeof(sf_probe));
    sf_probe.is_strict_mode = true;
    qjs_find_set_bit(&sf_probe, sizeof(sf_probe), &sf_is_strict_off, &sf_is_strict_mask);

    memset(&bc_probe, 0, sizeof(bc_probe));
    bc_probe.is_strict_mode = 1;
    qjs_find_set_bit(&bc_probe, sizeof(bc_probe), &bc_is_strict_off, &bc_is_strict_mask);

    memset(&str_probe, 0, sizeof(str_probe));
    str_probe.len = 0x7fffffffu;
    {
        const uint32_t *words = (const uint32_t *)&str_probe;
        size_t nwords = sizeof(str_probe) / sizeof(uint32_t);
        for (size_t i = 0; i < nwords; i++) {
            if (words[i] != 0) {
                str_len_off = (uint32_t)(i * sizeof(uint32_t));
                str_len_shift = (uint32_t)__builtin_ctz(words[i]);
                str_len_mask = words[i] >> str_len_shift;
                break;
            }
        }
    }

    memset(&str_probe, 0, sizeof(str_probe));
    str_probe.atom_type = 3u;
    qjs_find_set_bit(&str_probe, sizeof(str_probe), &str_atom_type_off, &str_atom_type_mask);

    memset(&str_probe, 0, sizeof(str_probe));
    str_probe.atom_type = JS_ATOM_TYPE_STRING;
    {
        const uint8_t *bytes = (const uint8_t *)&str_probe;
        str_atom_type_string = (uint32_t)bytes[str_atom_type_off];
    }

    memset(&str_probe, 0, sizeof(str_probe));
    str_probe.is_wide_char = 1u;
    qjs_find_set_bit(&str_probe, sizeof(str_probe), &str_is_wide_off, &str_is_wide_mask);

    memset(&str_probe, 0, sizeof(str_probe));
    str_probe.kind = 3u;
    qjs_find_set_bit(&str_probe, sizeof(str_probe), &str_kind_off, &str_kind_mask);

    f[QJS_ABI_VERSION]                = QJS_ABI_CURRENT_VERSION;
    f[QJS_ABI_FIELD_COUNT]            = QJS_ABI_NUM_FIELDS;
    f[QJS_ABI_HASH_LO]                = 0;
    f[QJS_ABI_HASH_HI]                = 0;

    f[QJS_ABI_SIZEOF_JSVALUE]         = (uint32_t)sizeof(JSValue);
    f[QJS_ABI_TAG_FIRST]              = (uint32_t)(int32_t)JS_TAG_FIRST;
    f[QJS_ABI_TAG_SYMBOL]             = (uint32_t)(int32_t)JS_TAG_SYMBOL;
    f[QJS_ABI_TAG_STRING]             = (uint32_t)(int32_t)JS_TAG_STRING;
    f[QJS_ABI_TAG_STRING_ROPE]        = (uint32_t)(int32_t)JS_TAG_STRING_ROPE;
    f[QJS_ABI_TAG_OBJECT]             = (uint32_t)(int32_t)JS_TAG_OBJECT;
    f[QJS_ABI_TAG_INT]                = (uint32_t)(int32_t)JS_TAG_INT;
    f[QJS_ABI_TAG_BOOL]               = (uint32_t)(int32_t)JS_TAG_BOOL;
    f[QJS_ABI_TAG_NULL]               = (uint32_t)(int32_t)JS_TAG_NULL;
    f[QJS_ABI_TAG_UNDEFINED]          = (uint32_t)(int32_t)JS_TAG_UNDEFINED;
    f[QJS_ABI_TAG_UNINITIALIZED]      = (uint32_t)(int32_t)JS_TAG_UNINITIALIZED;
    f[QJS_ABI_TAG_CATCH_OFFSET]       = (uint32_t)(int32_t)JS_TAG_CATCH_OFFSET;
    f[QJS_ABI_TAG_EXCEPTION]          = (uint32_t)(int32_t)JS_TAG_EXCEPTION;
    f[QJS_ABI_TAG_SHORT_BIG_INT]      = (uint32_t)(int32_t)JS_TAG_SHORT_BIG_INT;
    f[QJS_ABI_TAG_FLOAT64]            = (uint32_t)(int32_t)JS_TAG_FLOAT64;
#if defined(JS_NAN_BOXING) && JS_NAN_BOXING
    f[QJS_ABI_FLOAT64_TAG_ADDEND]     = (uint32_t)JS_FLOAT64_TAG_ADDEND;
#else
    f[QJS_ABI_FLOAT64_TAG_ADDEND]     = 0;
#endif

    f[QJS_ABI_OBJ_OFF_CLASS_ID]       = (uint32_t)offsetof(JSObject, class_id);
    f[QJS_ABI_OBJ_OFF_SHAPE]          = (uint32_t)offsetof(JSObject, shape);
    f[QJS_ABI_OBJ_OFF_PROP]           = (uint32_t)offsetof(JSObject, prop);
    f[QJS_ABI_OBJ_FAST_ARRAY_OFF]     = fast_array_off;
    f[QJS_ABI_OBJ_FAST_ARRAY_MASK]    = fast_array_mask;
    f[QJS_ABI_OBJ_EXTENSIBLE_OFF]     = extensible_off;
    f[QJS_ABI_OBJ_EXTENSIBLE_MASK]    = extensible_mask;
    f[QJS_ABI_OBJ_IS_EXOTIC_OFF]      = is_exotic_off;
    f[QJS_ABI_OBJ_IS_EXOTIC_MASK]     = is_exotic_mask;
    f[QJS_ABI_OBJ_OFF_ARRAY_SIZE]     = (uint32_t)offsetof(JSObject, u.array.u1.size);
    f[QJS_ABI_OBJ_OFF_ARRAY_VALUES]   = (uint32_t)offsetof(JSObject, u.array.u.values);
    f[QJS_ABI_OBJ_OFF_ARRAY_PTR]      = (uint32_t)offsetof(JSObject, u.array.u.ptr);
    f[QJS_ABI_OBJ_OFF_ARRAY_COUNT]    = (uint32_t)offsetof(JSObject, u.array.count);
    f[QJS_ABI_OBJ_OFF_ARRAY_TA]       = (uint32_t)offsetof(JSObject, u.array.u1.typed_array);
    f[QJS_ABI_OBJ_OFF_ARRAY_BUFFER]   = (uint32_t)offsetof(JSObject, u.array_buffer);
    f[QJS_ABI_OBJ_OFF_FUNC_BC]        = (uint32_t)offsetof(JSObject, u.func.function_bytecode);
    f[QJS_ABI_OBJ_OFF_FUNC_VAR_REFS]  = (uint32_t)offsetof(JSObject, u.func.var_refs);
    f[QJS_ABI_OBJ_OFF_FUNC_HOME_OBJ]  = (uint32_t)offsetof(JSObject, u.func.home_object);

    f[QJS_ABI_SIZEOF_JSPROPERTY]      = (uint32_t)sizeof(JSProperty);
    f[QJS_ABI_PROP_OFF_VALUE]         = (uint32_t)offsetof(JSProperty, u.value);
    f[QJS_ABI_SHAPE_OFF_PROTO]        = (uint32_t)offsetof(JSShape, proto);
    f[QJS_ABI_SHAPE_OFF_SHAPE_ID]     = (uint32_t)offsetof(JSShape, shape_id);
    f[QJS_ABI_VARREF_OFF_PVALUE]      = (uint32_t)offsetof(JSVarRef, pvalue);
    f[QJS_ABI_VARREF_OFF_VALUE]       = (uint32_t)offsetof(JSVarRef, value);
    f[QJS_ABI_BC_OFF_BYTECODE_BUF]    = (uint32_t)offsetof(JSFunctionBytecode, byte_code_buf);
    f[QJS_ABI_BC_OFF_BYTECODE_LEN]    = (uint32_t)offsetof(JSFunctionBytecode, byte_code_len);
    f[QJS_ABI_BC_OFF_CPOOL]           = (uint32_t)offsetof(JSFunctionBytecode, cpool);
    f[QJS_ABI_BC_OFF_AOT_SLOT]        = (uint32_t)offsetof(JSFunctionBytecode, aot_slot);
    f[QJS_ABI_BC_OFF_AOT_IC]          = (uint32_t)offsetof(JSFunctionBytecode, aot_ic);
    f[QJS_ABI_CTX_OFF_RT]             = (uint32_t)offsetof(JSContext, rt);
    f[QJS_ABI_CTX_OFF_INT_COUNTER]    = (uint32_t)offsetof(JSContext, interrupt_counter);
    f[QJS_ABI_CTX_OFF_GLOBAL_OBJ]     = (uint32_t)offsetof(JSContext, global_obj);
    f[QJS_ABI_CTX_STD_ARR_PROTO_OFF]  = std_arr_proto_off;
    f[QJS_ABI_CTX_STD_ARR_PROTO_MASK] = std_arr_proto_mask;
    f[QJS_ABI_CTX_OFF_CLASS_PROTO]    = (uint32_t)offsetof(JSContext, class_proto);
    f[QJS_ABI_RT_OFF_PROTO_EPOCH]     = (uint32_t)offsetof(JSRuntime, proto_epoch);
    f[QJS_ABI_RT_OFF_CUR_EXCEPTION]   = (uint32_t)offsetof(JSRuntime, current_exception);
    f[QJS_ABI_TA_OFF_BUFFER]          = (uint32_t)offsetof(JSTypedArray, buffer);
    f[QJS_ABI_AB_OFF_DETACHED]        = (uint32_t)offsetof(JSArrayBuffer, detached);
    f[QJS_ABI_AB_OFF_IMMUTABLE]       = (uint32_t)offsetof(JSArrayBuffer, immutable);
    f[QJS_ABI_SIZEOF_AOT_PROP_IC]     = QJS_AOT_PROP_IC_SIZE;
    f[QJS_ABI_REFCOUNT_NEG_OFFSET]    = (uint32_t)(offsetof(JSMallocBlockHeader, user_data) -
                                                   offsetof(JSMallocBlockHeader, ref_count));

    f[QJS_ABI_CLASS_OBJECT]           = (uint32_t)JS_CLASS_OBJECT;
    f[QJS_ABI_CLASS_ARRAY]            = (uint32_t)JS_CLASS_ARRAY;
    f[QJS_ABI_CLASS_BYTECODE_FUNC]    = (uint32_t)JS_CLASS_BYTECODE_FUNCTION;
    f[QJS_ABI_CLASS_UINT8C_ARRAY]     = (uint32_t)JS_CLASS_UINT8C_ARRAY;
    f[QJS_ABI_CLASS_INT8_ARRAY]       = (uint32_t)JS_CLASS_INT8_ARRAY;
    f[QJS_ABI_CLASS_UINT8_ARRAY]      = (uint32_t)JS_CLASS_UINT8_ARRAY;
    f[QJS_ABI_CLASS_INT16_ARRAY]      = (uint32_t)JS_CLASS_INT16_ARRAY;
    f[QJS_ABI_CLASS_UINT16_ARRAY]     = (uint32_t)JS_CLASS_UINT16_ARRAY;
    f[QJS_ABI_CLASS_INT32_ARRAY]      = (uint32_t)JS_CLASS_INT32_ARRAY;
    f[QJS_ABI_CLASS_UINT32_ARRAY]     = (uint32_t)JS_CLASS_UINT32_ARRAY;
    f[QJS_ABI_CLASS_BIGINT64_ARRAY]   = (uint32_t)JS_CLASS_BIG_INT64_ARRAY;
    f[QJS_ABI_CLASS_BIGUINT64_ARRAY]  = (uint32_t)JS_CLASS_BIG_UINT64_ARRAY;
    f[QJS_ABI_CLASS_FLOAT16_ARRAY]    = (uint32_t)JS_CLASS_FLOAT16_ARRAY;
    f[QJS_ABI_CLASS_FLOAT32_ARRAY]    = (uint32_t)JS_CLASS_FLOAT32_ARRAY;
    f[QJS_ABI_CLASS_FLOAT64_ARRAY]    = (uint32_t)JS_CLASS_FLOAT64_ARRAY;

    f[QJS_ABI_RT_OFF_CUR_STACK_FRAME] = (uint32_t)offsetof(JSRuntime, current_stack_frame);
    f[QJS_ABI_SF_OFF_CUR_PC]          = (uint32_t)offsetof(JSStackFrame, cur_pc);

    f[QJS_ABI_SF_IS_CTOR_OFF]         = sf_is_ctor_off;
    f[QJS_ABI_SF_IS_CTOR_MASK]        = sf_is_ctor_mask;
    f[QJS_ABI_AB_OFF_MAX_BYTE_LEN]    = (uint32_t)offsetof(JSArrayBuffer, max_byte_length);

    f[QJS_ABI_OBJ_IS_PROTO_OFF]       = is_proto_off;
    f[QJS_ABI_OBJ_IS_PROTO_MASK]      = is_proto_mask;
    f[QJS_ABI_CTX_OFF_GLOBAL_VAR_OBJ] = (uint32_t)offsetof(JSContext, global_var_obj);
    f[QJS_ABI_RT_OFF_STACK_LIMIT]     = (uint32_t)offsetof(JSRuntime, stack_limit);
    f[QJS_ABI_RT_OFF_AOT_NEW_TARGET]  = (uint32_t)offsetof(JSRuntime, aot_cur_new_target);
    f[QJS_ABI_BC_OFF_REALM]           = (uint32_t)offsetof(JSFunctionBytecode, realm);
    f[QJS_ABI_BC_OFF_VAR_REF_COUNT]   = (uint32_t)offsetof(JSFunctionBytecode, var_ref_count);
    f[QJS_ABI_BC_IS_STRICT_OFF]       = bc_is_strict_off;
    f[QJS_ABI_BC_IS_STRICT_MASK]      = bc_is_strict_mask;
    f[QJS_ABI_SIZEOF_STACK_FRAME]     = (uint32_t)sizeof(JSStackFrame);
    f[QJS_ABI_SF_OFF_PREV_FRAME]      = (uint32_t)offsetof(JSStackFrame, prev_frame);
    f[QJS_ABI_SF_OFF_CUR_FUNC]        = (uint32_t)offsetof(JSStackFrame, cur_func);
    f[QJS_ABI_SF_OFF_ARG_BUF]         = (uint32_t)offsetof(JSStackFrame, arg_buf);
    f[QJS_ABI_SF_OFF_ARG_COUNT]       = (uint32_t)offsetof(JSStackFrame, arg_count);
    f[QJS_ABI_SF_IS_STRICT_OFF]       = sf_is_strict_off;
    f[QJS_ABI_SF_IS_STRICT_MASK]      = sf_is_strict_mask;
    f[QJS_ABI_BC_OFF_AOT_SPEC_BUDGET] = (uint32_t)offsetof(JSFunctionBytecode, aot_spec_budget);
    f[QJS_ABI_STR_OFF_LEN]            = str_len_off;
    f[QJS_ABI_STR_LEN_SHIFT]          = str_len_shift;
    f[QJS_ABI_STR_LEN_MASK]           = str_len_mask;
    f[QJS_ABI_STR_ATOM_TYPE_OFF]      = str_atom_type_off;
    f[QJS_ABI_STR_ATOM_TYPE_MASK]     = str_atom_type_mask;
    f[QJS_ABI_STR_ATOM_TYPE_STRING]   = str_atom_type_string;
    f[QJS_ABI_ROPE_OFF_LEN]           = (uint32_t)offsetof(JSStringRope, len);
    f[QJS_ABI_RT_OFF_ATOM_ARRAY]      = (uint32_t)offsetof(JSRuntime, atom_array);
    f[QJS_ABI_ATOM_UNDEFINED]         = (uint32_t)JS_ATOM_undefined;
    f[QJS_ABI_ATOM_BOOLEAN]           = (uint32_t)JS_ATOM_boolean;
    f[QJS_ABI_ATOM_NUMBER]            = (uint32_t)JS_ATOM_number;
    f[QJS_ABI_ATOM_STRING]            = (uint32_t)JS_ATOM_string;
    f[QJS_ABI_ATOM_OBJECT]            = (uint32_t)JS_ATOM_object;
    f[QJS_ABI_ATOM_FUNCTION]          = (uint32_t)JS_ATOM_function;
    f[QJS_ABI_ATOM_SYMBOL]            = (uint32_t)JS_ATOM_symbol;
    f[QJS_ABI_ATOM_BIGINT]            = (uint32_t)JS_ATOM_bigint;
    f[QJS_ABI_STR_IS_WIDE_OFF]        = str_is_wide_off;
    f[QJS_ABI_STR_IS_WIDE_MASK]       = str_is_wide_mask;
    f[QJS_ABI_STR_KIND_OFF]           = str_kind_off;
    f[QJS_ABI_STR_KIND_MASK]          = str_kind_mask;
    f[QJS_ABI_STR_OFF_BUF8]           = (uint32_t)sizeof(JSString);
    f[QJS_ABI_RT_OFF_AOT_GCONST]      = (uint32_t)offsetof(JSRuntime, aot_gconst);
    f[QJS_ABI_OBJ_NUM_ELEMS_OFF]      = num_elems_off;
    f[QJS_ABI_OBJ_NUM_ELEMS_MASK]     = num_elems_mask;
    f[QJS_ABI_BC_OFF_AOT_FALLBACK_SLOT] = (uint32_t)offsetof(JSFunctionBytecode, aot_fallback_slot);

    f[QJS_ABI_ROPE_OFF_LEFT]          = (uint32_t)offsetof(JSStringRope, left);

    uint64_t h = qjs_abi_fnv1a(f, QJS_ABI_NUM_FIELDS);
    f[QJS_ABI_HASH_LO] = (uint32_t)h;
    f[QJS_ABI_HASH_HI] = (uint32_t)(h >> 32);

    uint32_t n = cap < QJS_ABI_NUM_FIELDS ? cap : QJS_ABI_NUM_FIELDS;
    memcpy(out, f, n * sizeof(uint32_t));
    return QJS_ABI_NUM_FIELDS;
}

/*
 * Standard realm builtin function lookup for Tier 1.5 intrinsics.
 * Index layout (aligned with internal/aotbridge):
 *   [0]  Math.sqrt          [1]  Math.abs           [2]  Math.floor
 *   [3]  Math.ceil          [4]  Math.trunc         [5]  Math.min
 *   [6]  Math.max           [7]  Math.imul
 *   [8]  Array.prototype.push
 *   [9]  Array.prototype.pop
 *   [10] Function.prototype.call
 *   [11] String.prototype.charCodeAt
 */
#define QJS_BUILTIN_FUNC_COUNT 12u

static JSValue qjs_get_own_data_prop_str(JSContext *ctx, JSValueConst obj,
                                         const char *name)
{
    if (JS_VALUE_GET_TAG(obj) != JS_TAG_OBJECT)
        return JS_UNDEFINED;
    JSAtom atom = JS_NewAtom(ctx, name);
    if (atom == JS_ATOM_NULL)
        return JS_UNDEFINED;
    JSObject *p = JS_VALUE_GET_OBJ(obj);
    JSProperty *pr = NULL;
    JSShapeProperty *prs = find_own_property(&pr, p, atom);
    JSValue val = JS_UNDEFINED;
    if (prs && ((prs->flags & JS_PROP_TMASK) == 0 ||
                (prs->flags & JS_PROP_TMASK) == JS_PROP_AUTOINIT)) {
        val = JS_GetProperty(ctx, obj, atom);
        if (JS_IsException(val)) {
            JS_FreeValue(ctx, JS_GetException(ctx));
            val = JS_UNDEFINED;
        }
    }
    JS_FreeAtom(ctx, atom);
    return val;
}

static uint64_t qjs_take_cfunc_ff(JSContext *ctx, JSValue val,
                                  double (*fn)(double))
{
    uint64_t res = 0;
    if (JS_VALUE_GET_TAG(val) == JS_TAG_OBJECT) {
        JSObject *p = JS_VALUE_GET_OBJ(val);
        if (p->class_id == JS_CLASS_C_FUNCTION &&
            p->u.cfunc.cproto == JS_CFUNC_f_f &&
            p->u.cfunc.c_function.f_f == fn) {
            res = (uint64_t)val;
        }
    }
    JS_FreeValue(ctx, val);
    return res;
}

static uint64_t qjs_take_cfunc_generic(JSContext *ctx, JSValue val,
                                       JSCFunction *fn)
{
    uint64_t res = 0;
    if (JS_VALUE_GET_TAG(val) == JS_TAG_OBJECT) {
        JSObject *p = JS_VALUE_GET_OBJ(val);
        if (p->class_id == JS_CLASS_C_FUNCTION &&
            p->u.cfunc.cproto == JS_CFUNC_generic &&
            p->u.cfunc.c_function.generic == fn) {
            res = (uint64_t)val;
        }
    }
    JS_FreeValue(ctx, val);
    return res;
}

static uint64_t qjs_take_cfunc_magic(JSContext *ctx, JSValue val,
                                     JSCFunctionMagic *fn, int16_t magic)
{
    uint64_t res = 0;
    if (JS_VALUE_GET_TAG(val) == JS_TAG_OBJECT) {
        JSObject *p = JS_VALUE_GET_OBJ(val);
        if (p->class_id == JS_CLASS_C_FUNCTION &&
            p->u.cfunc.cproto == JS_CFUNC_generic_magic &&
            p->u.cfunc.c_function.generic_magic == fn &&
            p->u.cfunc.magic == magic) {
            res = (uint64_t)val;
        }
    }
    JS_FreeValue(ctx, val);
    return res;
}

QJS_AOT_EXPORT uint32_t QJS_GetBuiltinFuncs(JSContext *ctx, uint64_t *out,
                                            uint32_t cap)
{
    if (!out || cap == 0)
        return QJS_BUILTIN_FUNC_COUNT;

    uint32_t n = cap < QJS_BUILTIN_FUNC_COUNT ? cap : QJS_BUILTIN_FUNC_COUNT;
    memset(out, 0, n * sizeof(uint64_t));
    if (!ctx)
        return n;

    uint64_t tmp[QJS_BUILTIN_FUNC_COUNT];
    memset(tmp, 0, sizeof(tmp));

    JSValue math_obj = qjs_get_own_data_prop_str(ctx, ctx->global_obj, "Math");
    if (JS_VALUE_GET_TAG(math_obj) == JS_TAG_OBJECT) {
        tmp[0] = qjs_take_cfunc_ff(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "sqrt"), js_math_sqrt);
        tmp[1] = qjs_take_cfunc_ff(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "abs"), js_math_fabs);
        tmp[2] = qjs_take_cfunc_ff(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "floor"), js_math_floor);
        tmp[3] = qjs_take_cfunc_ff(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "ceil"), js_math_ceil);
        tmp[4] = qjs_take_cfunc_ff(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "trunc"), js_math_trunc);
        tmp[5] = qjs_take_cfunc_magic(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "min"), js_math_min_max, 0);
        tmp[6] = qjs_take_cfunc_magic(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "max"), js_math_min_max, 1);
        tmp[7] = qjs_take_cfunc_generic(ctx, qjs_get_own_data_prop_str(ctx, math_obj, "imul"), js_math_imul);
    }
    JS_FreeValue(ctx, math_obj);

    JSValueConst arr_proto = ctx->class_proto[JS_CLASS_ARRAY];
    tmp[8] = qjs_take_cfunc_magic(ctx, qjs_get_own_data_prop_str(ctx, arr_proto, "push"), js_array_push, 0);
    tmp[9] = qjs_take_cfunc_magic(ctx, qjs_get_own_data_prop_str(ctx, arr_proto, "pop"), js_array_pop, 0);

    tmp[10] = qjs_take_cfunc_generic(ctx, qjs_get_own_data_prop_str(ctx, ctx->function_proto, "call"), js_function_call);

    JSValueConst str_proto = ctx->class_proto[JS_CLASS_STRING];
    tmp[11] = qjs_take_cfunc_generic(ctx, qjs_get_own_data_prop_str(ctx, str_proto, "charCodeAt"), js_string_charCodeAt);

    memcpy(out, tmp, n * sizeof(uint64_t));
    return n;
}

/* --- AOT binding, bytecode tree inspection & snapshot cleanup --- */

static JSFunctionBytecode *qjs_unwrap_bytecode_inner(JSValueConst val)
{
    int tag = JS_VALUE_GET_TAG(val);
    if (tag == JS_TAG_FUNCTION_BYTECODE)
        return (JSFunctionBytecode *)JS_VALUE_GET_PTR(val);
    if (tag == JS_TAG_OBJECT) {
        JSObject *p = JS_VALUE_GET_OBJ(val);
        if (p->class_id == JS_CLASS_BYTECODE_FUNCTION)
            return p->u.func.function_bytecode;
    }
    return NULL;
}

static JSFunctionBytecode *qjs_unwrap_bytecode(JSValueConst val)
{
    if (JS_VALUE_GET_TAG(val) == JS_TAG_MODULE) {
        JSModuleDef *m = (JSModuleDef *)JS_VALUE_GET_PTR(val);
        if (!m || JS_IsUndefined(m->func_obj))
            return NULL;
        return qjs_unwrap_bytecode_inner(m->func_obj);
    }
    return qjs_unwrap_bytecode_inner(val);
}

static int32_t qjs_bind_aot_bc(JSContext *ctx, JSFunctionBytecode *b,
                               uint32_t table_slot, uint32_t ic_count)
{
    if (!b || b->func_kind != JS_FUNC_NORMAL)
        return -1;
    if (table_slot == 0) {
        b->aot_slot = 0;
        b->aot_fallback_slot = 0;
        b->aot_spec_budget = 0;
        b->aot_deopt_count = 0;
        b->aot_ic_count = 0;
        if (b->aot_ic) {
            js_free_rt(ctx->rt, b->aot_ic);
            b->aot_ic = NULL;
        }
        return 0;
    }
    void *new_ic = NULL;
    if (ic_count > 0) {
        if (ic_count > (UINT32_MAX / QJS_AOT_PROP_IC_SIZE))
            return -2;
        new_ic = js_mallocz(ctx, (size_t)ic_count * QJS_AOT_PROP_IC_SIZE);
        if (!new_ic)
            return -2;
    }
    if (b->aot_ic)
        js_free_rt(ctx->rt, b->aot_ic);
    b->aot_ic = new_ic;
    b->aot_ic_count = ic_count;
    b->aot_slot = table_slot;
    b->aot_fallback_slot = 0;
    b->aot_deopt_count = 0;
    b->aot_spec_budget = (ic_count > 0) ? ctx->rt->aot_spec_threshold : 0;
    return 0;
}

QJS_AOT_EXPORT int32_t QJS_BindAOTSlot(JSContext *ctx, JSValueConst func_or_bc,
                                       uint32_t table_slot, uint32_t ic_count)
{
    JSFunctionBytecode *b = qjs_unwrap_bytecode(func_or_bc);
    return qjs_bind_aot_bc(ctx, b, table_slot, ic_count);
}

QJS_AOT_EXPORT int32_t QJS_UnbindAOT(JSContext *ctx, JSValueConst func_or_bc)
{
    JSFunctionBytecode *b = qjs_unwrap_bytecode(func_or_bc);
    return qjs_bind_aot_bc(ctx, b, 0, 0);
}

static void qjs_clear_regexp_cache(JSRuntime *rt);
static uint32_t qjs_unbind_regexp_slots(JSRuntime *rt, const uint32_t *slots,
                                        uint32_t count, bool sorted);

QJS_AOT_EXPORT uint32_t QJS_UnbindAllAOT(JSContext *ctx)
{
    JSRuntime *rt = ctx->rt;
    struct list_head *el;
    uint32_t count = 0;

    /* Clearing aot_inlined drops QJS_AOT_BC_TARGET, after which freeing
       those bytecodes would not bump target_gen: stop every existing epoch
       cell from revalidating instead. */
    qjs_spec_targets_reset(rt);

    list_for_each(el, &rt->gc_obj_list) {
        JSGCObjectHeader *p = list_entry(el, JSGCObjectHeader, link);
        if (JS_GC_TYPE(p) == JS_GC_OBJ_TYPE_FUNCTION_BYTECODE) {
            JSFunctionBytecode *b = (JSFunctionBytecode *)p;
            b->call_count = 0;
            b->aot_inlined = 0;
            if (b->aot_slot != 0 || b->aot_fallback_slot != 0 || b->aot_ic != NULL) {
                if (b->aot_slot != 0 || b->aot_fallback_slot != 0)
                    count++;
                b->aot_slot = 0;
                b->aot_fallback_slot = 0;
                b->aot_spec_budget = 0;
                b->aot_deopt_count = 0;
                b->aot_ic_count = 0;
                if (b->aot_ic) {
                    js_free_rt(rt, b->aot_ic);
                    b->aot_ic = NULL;
                }
            }
        }
    }
    qjs_clear_shape_id_cache(rt);
    qjs_clear_ctor_cache();
    qjs_clear_regexp_cache(rt);
    return count;
}

static bool qjs_slot_in_list(uint32_t target, const uint32_t *slots,
                             uint32_t count, bool sorted)
{
    if (sorted) {
        uint32_t lo = 0, hi = count;
        while (lo < hi) {
            uint32_t mid = lo + (hi - lo) / 2;
            uint32_t v = slots[mid];
            if (v == target)
                return true;
            if (v < target)
                lo = mid + 1;
            else
                hi = mid;
        }
        return false;
    }
    for (uint32_t i = 0; i < count; i++) {
        if (slots[i] == target)
            return true;
    }
    return false;
}

/*
 * Safely unbinds every live JSFunctionBytecode whose aot_slot matches any
 * element in slots[0..count-1], avoiding raw JSFunctionBytecode* dereferences
 * after GC.
 */
QJS_AOT_EXPORT uint32_t QJS_UnbindSlots(JSContext *ctx, const uint32_t *slots,
                                        uint32_t count)
{
    if (!slots || count == 0)
        return 0;

    bool sorted = true;
    for (uint32_t i = 1; i < count; i++) {
        if (slots[i] < slots[i - 1]) {
            sorted = false;
            break;
        }
    }

    JSRuntime *rt = ctx->rt;
    struct list_head *el;
    uint32_t unbound = 0;

    list_for_each(el, &rt->gc_obj_list) {
        JSGCObjectHeader *p = list_entry(el, JSGCObjectHeader, link);
        if (JS_GC_TYPE(p) == JS_GC_OBJ_TYPE_FUNCTION_BYTECODE) {
            JSFunctionBytecode *b = (JSFunctionBytecode *)p;
            bool match_slot = (b->aot_slot != 0 &&
                               qjs_slot_in_list(b->aot_slot, slots, count, sorted));
            bool match_fb = (b->aot_fallback_slot != 0 &&
                             qjs_slot_in_list(b->aot_fallback_slot, slots, count, sorted));
            if (match_slot || match_fb) {
                b->aot_slot = 0;
                b->aot_fallback_slot = 0;
                b->aot_spec_budget = 0;
                b->aot_deopt_count = 0;
                b->aot_ic_count = 0;
                b->call_count = 0;
                if (b->aot_ic) {
                    js_free_rt(rt, b->aot_ic);
                    b->aot_ic = NULL;
                }
                unbound++;
            }
        }
    }
    unbound += qjs_unbind_regexp_slots(rt, slots, count, sorted);
    return unbound;
}

QJS_AOT_EXPORT uint32_t QJS_CountActiveAOT(JSContext *ctx)
{
    JSRuntime *rt = ctx->rt;
    struct list_head *el;
    uint32_t count = 0;

    list_for_each(el, &rt->gc_obj_list) {
        JSGCObjectHeader *p = list_entry(el, JSGCObjectHeader, link);
        if (JS_GC_TYPE(p) == JS_GC_OBJ_TYPE_FUNCTION_BYTECODE) {
            JSFunctionBytecode *b = (JSFunctionBytecode *)p;
            if (b->aot_slot != 0)
                count++;
        }
    }
    return count;
}

QJS_AOT_EXPORT uint32_t QJS_GetFunctionBytecode(JSValueConst val)
{
    return (uint32_t)(uintptr_t)qjs_unwrap_bytecode(val);
}

QJS_AOT_EXPORT int32_t QJS_BindAOTByPtr(JSContext *ctx, uint32_t bc_ptr,
                                        uint32_t table_slot, uint32_t ic_count)
{
    JSFunctionBytecode *b = (JSFunctionBytecode *)(uintptr_t)bc_ptr;
    return qjs_bind_aot_bc(ctx, b, table_slot, ic_count);
}

QJS_AOT_EXPORT int32_t QJS_GetBytecodeCpoolCount(uint32_t bc_ptr)
{
    JSFunctionBytecode *b = (JSFunctionBytecode *)(uintptr_t)bc_ptr;
    if (!b)
        return 0;
    return b->cpool_count;
}

/* Returns a borrowed JSValue from b->cpool[idx], or JS_UNDEFINED if OOB. */
QJS_AOT_EXPORT JSValueConst QJS_GetBytecodeCpool(uint32_t bc_ptr, uint32_t idx)
{
    JSFunctionBytecode *b = (JSFunctionBytecode *)(uintptr_t)bc_ptr;
    if (!b || !b->cpool || idx >= (uint32_t)b->cpool_count)
        return JS_UNDEFINED;
    return b->cpool[idx];
}

/* Serializes a JS_TAG_FUNCTION_BYTECODE or JS_TAG_MODULE value as (ptr<<32|len). */
QJS_AOT_EXPORT uint64_t QJS_WriteBytecode(JSContext *ctx, JSValueConst val)
{
    size_t len = 0;
    uint8_t *buf = JS_WriteObject(ctx, &len, val, JS_WRITE_OBJ_BYTECODE);
    if (!buf)
        return UINT64_MAX;
    return ((uint64_t)(uintptr_t)buf << 32) | (uint32_t)len;
}

/* --- Phase 4 automatic hot-function tier-up --- */

#ifdef __wasm__
__attribute__((import_module("env"), import_name("jsHostTierUp")))
extern int32_t jsHostTierUp(
    const uint8_t *bc_buf, uint32_t bc_len,
    uint32_t *slots, uint32_t *ic_counts, uint32_t func_count);
__attribute__((import_module("env"), import_name("jsHostSpeculate")))
extern uint32_t jsHostSpeculate(
    uint32_t ctx_ptr, uint32_t bc_ptr,
    uint32_t *inlined_bcs, uint32_t max_inlined);
__attribute__((import_module("env"), import_name("jsHostCompileRegExp")))
extern uint32_t jsHostCompileRegExp(
    const uint8_t *bc_buf, uint32_t bc_len, uint32_t *evicted_slot);
#else
static int32_t jsHostTierUp(
    const uint8_t *bc_buf, uint32_t bc_len,
    uint32_t *slots, uint32_t *ic_counts, uint32_t func_count)
{
    (void)bc_buf; (void)bc_len; (void)slots; (void)ic_counts; (void)func_count;
    return 0;
}
static uint32_t jsHostSpeculate(
    uint32_t ctx_ptr, uint32_t bc_ptr,
    uint32_t *inlined_bcs, uint32_t max_inlined)
{
    (void)ctx_ptr; (void)bc_ptr; (void)inlined_bcs; (void)max_inlined;
    return 0;
}
static uint32_t jsHostCompileRegExp(
    const uint8_t *bc_buf, uint32_t bc_len, uint32_t *evicted_slot)
{
    (void)bc_buf; (void)bc_len; (void)evicted_slot;
    return 0;
}
#endif

QJS_AOT_EXPORT void QJS_SetSpeculateThreshold(JSContext *ctx, uint32_t threshold)
{
    if (!ctx || !ctx->rt)
        return;
    ctx->rt->aot_spec_threshold = threshold;
}

QJS_AOT_EXPORT uint32_t QJS_GetSpeculateThreshold(JSContext *ctx)
{
    if (!ctx || !ctx->rt)
        return 0;
    return ctx->rt->aot_spec_threshold;
}

QJS_AOT_EXPORT void QJS_SetTierUpThreshold(JSContext *ctx, uint32_t threshold)
{
    if (!ctx || !ctx->rt)
        return;
    if (threshold >= 0xFFFFu)
        threshold = 0xFFFEu;
    ctx->rt->aot_tierup_threshold = (uint16_t)threshold;
}

QJS_AOT_EXPORT uint32_t QJS_GetTierUpThreshold(JSContext *ctx)
{
    if (!ctx || !ctx->rt)
        return 0;
    return (uint32_t)ctx->rt->aot_tierup_threshold;
}

#define QJS_AOT_TIERUP_MAX_DEPTH 256u
#define QJS_AOT_TIERUP_MAX_FUNCS 4096u

typedef struct QJSTierUpList {
    JSFunctionBytecode **items;
    uint32_t count;
    uint32_t cap;
    bool overflow;
} QJSTierUpList;

static void qjs_collect_bc_preorder(JSFunctionBytecode *b,
                                    QJSTierUpList *list, uint32_t depth)
{
    if (!b || list->overflow || depth > QJS_AOT_TIERUP_MAX_DEPTH) {
        list->overflow = true;
        return;
    }
    if (list->count >= list->cap) {
        uint32_t new_cap = list->cap ? list->cap * 2u : 64u;
        if (new_cap > QJS_AOT_TIERUP_MAX_FUNCS)
            new_cap = QJS_AOT_TIERUP_MAX_FUNCS;
        if (list->count >= new_cap) {
            list->overflow = true;
            return;
        }
        JSFunctionBytecode **grown = (JSFunctionBytecode **)realloc(
            list->items, (size_t)new_cap * sizeof(JSFunctionBytecode *));
        if (!grown) {
            list->overflow = true;
            return;
        }
        list->items = grown;
        list->cap = new_cap;
    }
    list->items[list->count++] = b;
    for (int i = 0; i < b->cpool_count; i++) {
        if (JS_VALUE_GET_TAG(b->cpool[i]) == JS_TAG_FUNCTION_BYTECODE) {
            JSFunctionBytecode *child =
                (JSFunctionBytecode *)JS_VALUE_GET_PTR(b->cpool[i]);
            qjs_collect_bc_preorder(child, list, depth + 1u);
            if (list->overflow)
                return;
        }
    }
}

static bool aot_in_tierup = false;

static __attribute__((noinline)) bool qjs_aot_try_tierup(JSRuntime *rt,
                                                         JSFunctionBytecode *b)
{
    JSContext *ctx = b->realm;
    if (!ctx || aot_in_tierup)
        return false;

    /* Mark permanently attempted so recursive/uncompilable functions never re-trigger. */
    b->call_count = 0xFFFFu;
    aot_in_tierup = true;

    /* Tier-up is transparent: preserve exception state and swallow OOM silently. */
    JSValue saved_exc = rt->current_exception;
    rt->current_exception = JS_UNINITIALIZED;

    QJSTierUpList list = { NULL, 0, 0, false };
    uint32_t *slots = NULL;
    uint32_t *ic_counts = NULL;
    uint8_t *bc_buf = NULL;
    size_t bc_len = 0;

    qjs_collect_bc_preorder(b, &list, 0);
    if (list.overflow || list.count == 0)
        goto done;

    slots = (uint32_t *)malloc((size_t)list.count * sizeof(uint32_t));
    ic_counts = (uint32_t *)calloc((size_t)list.count, sizeof(uint32_t));
    if (!slots || !ic_counts)
        goto done;

    for (uint32_t i = 0; i < list.count; i++)
        slots[i] = list.items[i]->aot_slot;

    bc_buf = JS_WriteObject(ctx, &bc_len,
                            JS_MKPTR(JS_TAG_FUNCTION_BYTECODE, b),
                            JS_WRITE_OBJ_BYTECODE);
    if (!bc_buf || bc_len == 0 || bc_len > UINT32_MAX)
        goto done;

    int32_t n = jsHostTierUp(bc_buf, (uint32_t)bc_len,
                             slots, ic_counts, list.count);
    if (n > 0) {
        for (uint32_t i = 0; i < list.count; i++) {
            JSFunctionBytecode *fn = list.items[i];
            if (slots[i] != 0 && fn->aot_slot == 0) {
                if (qjs_bind_aot_bc(ctx, fn, slots[i], ic_counts[i]) == 0)
                    fn->call_count = 0xFFFFu;
            }
        }
    }

done:
    if (bc_buf)
        js_free(ctx, bc_buf);
    free(ic_counts);
    free(slots);
    free(list.items);
    if (!JS_IsUninitialized(rt->current_exception))
        JS_FreeValueRT(rt, rt->current_exception);
    rt->current_exception = saved_exc;
    aot_in_tierup = false;
    return b->aot_slot != 0;
}

static bool qjs_aot_maybe_tierup(JSRuntime *rt, JSFunctionBytecode *b)
{
    if (unlikely(b->func_kind != JS_FUNC_NORMAL || b->call_count == 0xFFFFu))
        return false;
    if (likely(++b->call_count < rt->aot_tierup_threshold))
        return false;
    return qjs_aot_try_tierup(rt, b);
}

/*
 * Invoked from a Tier 1 baseline function prologue once b->aot_spec_budget
 * counts down to zero. Calls env.jsHostSpeculate so Go can inspect live IC
 * feedback, compile a specialized Tier 1.5 Wasm function with guarded small-
 * method inlining and speculative numeric field unboxing, and install it into
 * b->aot_slot while preserving the Tier 1 slot in b->aot_fallback_slot.
 */
QJS_AOT_EXPORT void qjs_rt_speculate(JSContext *ctx, uint32_t bc_ptr)
{
    if (unlikely(!ctx || !ctx->rt || !bc_ptr || aot_in_tierup))
        return;
    JSFunctionBytecode *b = (JSFunctionBytecode *)(uintptr_t)bc_ptr;
    b->aot_spec_budget = 0;
    if (unlikely(b->aot_slot == 0 || b->aot_fallback_slot != 0))
        return;

    aot_in_tierup = true;
    qjs_gconst_ensure(ctx->rt);
    uint32_t inlined_buf[33];
    inlined_buf[0] = 0;

    uint32_t new_slot = jsHostSpeculate(
        (uint32_t)(uintptr_t)ctx, bc_ptr, inlined_buf, 32);
    if (new_slot != 0) {
        uint32_t n = inlined_buf[0];
        if (n > 32)
            n = 32;
        for (uint32_t i = 0; i < n; i++) {
            uint32_t cb_ptr = inlined_buf[1 + i];
            if (cb_ptr != 0) {
                JSFunctionBytecode *cb = (JSFunctionBytecode *)(uintptr_t)cb_ptr;
                qjs_spec_mark_target(cb);
            }
        }
        b->aot_fallback_slot = b->aot_slot;
        b->aot_slot = new_slot;
    }
    aot_in_tierup = false;
}

/*
 * Cold deoptimization handler called by a Tier 1.5 speculative function right
 * before returning JS_UNINITIALIZED on a speculative guard mismatch.
 * Permanently reverts b->aot_slot to the Tier 1 baseline slot to avoid deopt
 * thrashing.
 */
QJS_AOT_EXPORT void qjs_rt_deopt(JSContext *ctx, JSValueConst func_obj)
{
    (void)ctx;
    if (unlikely(JS_VALUE_GET_TAG(func_obj) != JS_TAG_OBJECT))
        return;
    JSObject *p = JS_VALUE_GET_OBJ(func_obj);
    if (unlikely(p->class_id != JS_CLASS_BYTECODE_FUNCTION))
        return;
    JSFunctionBytecode *b = p->u.func.function_bytecode;
    if (!b || b->aot_fallback_slot == 0)
        return;
    b->aot_deopt_count++;
    b->aot_slot = b->aot_fallback_slot;
    b->aot_fallback_slot = 0;
    b->aot_spec_budget = 0;
}

