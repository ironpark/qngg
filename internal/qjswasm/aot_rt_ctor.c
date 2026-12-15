#define QJS_CTOR_CACHE_SETS       128u
#define QJS_CTOR_CACHE_WAYS       2u
#define QJS_CTOR_CACHE_TOTAL      (QJS_CTOR_CACHE_SETS * QJS_CTOR_CACHE_WAYS)
#define QJS_CTOR_SHAPE_MAX_PROPS  8u

enum {
    QJS_CTOR_MODE_EMPTY       = 0,
    QJS_CTOR_MODE_DIRECT_FILL = 1,
    QJS_CTOR_MODE_DELEGATED   = 2,
    QJS_CTOR_MODE_SLOW        = 3
};

enum {
    QJS_CTOR_SRC_CONST        = 0,
    QJS_CTOR_SRC_ARG          = 1,
    QJS_CTOR_SRC_ARG_OR_CONST = 2
};

/*
 * Zero-GC-reference cache for hot constructors (both direct JS constructors
 * and Prototype.js-style `this.<init>.apply(this, arguments)` wrappers).
 * Every cached entry marks its bytecode(s) QJS_AOT_BC_CTOR so freeing one
 * bumps rt->proto_epoch, and the prototypes it holds is_prototype so
 * mutating or freeing one does. The constructor and init function are matched
 * by address and then by bytecode, so a function allocated at the address of
 * a freed one hits only if it runs the same code, which the entry was built
 * from: freeing a function does not need to bump proto_epoch. No JSShape* or
 * refcounted JSValue is ever retained.
 */
typedef struct QJSCtorCacheEntry {
    uintptr_t rt;
    uintptr_t fn_obj;
    uintptr_t orig_bc;
    uintptr_t proto;
    uintptr_t init_holder;
    uintptr_t init_fn;
    uintptr_t init_bc;
    uintptr_t fn_proto;
    uintptr_t apply_fn;
    uint32_t  proto_epoch;
    uint32_t  fn_shape_id;
    uint32_t  proto_slot_off;
    uint32_t  init_slot_off;
    uint32_t  init_shape_id;
    uint32_t  apply_slot_off;
    uint32_t  shape_hash;
    uint8_t   mode;
    uint8_t   delegated;
    uint8_t   prop_count;
    uint8_t   call_pc_off;
    uint32_t  atoms[QJS_CTOR_SHAPE_MAX_PROPS];
    uint8_t   src_kind[QJS_CTOR_SHAPE_MAX_PROPS];
    uint8_t   src_arg[QJS_CTOR_SHAPE_MAX_PROPS];
    JSValue   src_const[QJS_CTOR_SHAPE_MAX_PROPS];
} QJSCtorCacheEntry;

static QJSCtorCacheEntry qjs_ctor_cache[QJS_CTOR_CACHE_TOTAL];

static void qjs_clear_ctor_cache(void)
{
    memset(qjs_ctor_cache, 0, sizeof(qjs_ctor_cache));
}

static inline uint32_t qjs_ctor_cache_set(const JSObject *p)
{
    return (((uint32_t)(uintptr_t)p * 2654435761u) >> 25) &
           (QJS_CTOR_CACHE_SETS - 1u);
}

static JSShape *qjs_find_final_shape_hashed(JSRuntime *rt, JSObject *proto,
                                            uint32_t h, int32_t prop_count,
                                            const uint32_t *atoms)
{
    uint32_t h1 = get_shape_hash(h, rt->shape_hash_bits);
    for (JSShape *sh = rt->shape_hash[h1]; sh != NULL; sh = sh->shape_hash_next) {
        if (sh->hash == h && sh->proto == proto &&
            sh->prop_count == prop_count && sh->deleted_prop_count == 0) {
            const JSShapeProperty *pr = get_shape_prop(sh);
            bool match = true;
            for (int32_t i = 0; i < prop_count; i++) {
                if (pr[i].atom != (JSAtom)atoms[i] ||
                    pr[i].flags != JS_PROP_C_W_E) {
                    match = false;
                    break;
                }
            }
            if (match)
                return sh;
        }
    }
    return NULL;
}

static JSShape *qjs_find_final_shape(JSRuntime *rt, JSObject *proto,
                                     int32_t prop_count,
                                     const uint32_t *atoms)
{
    uint32_t h = shape_initial_hash(proto);
    for (int32_t i = 0; i < prop_count; i++)
        h = shape_hash(rt, h, (JSAtom)atoms[i], JS_PROP_C_W_E);
    return qjs_find_final_shape_hashed(rt, proto, h, prop_count, atoms);
}

/*
 * Fast fixed-shape plain JSObject constructor helper. Allocates a fresh
 * JS_CLASS_OBJECT with prototype `proto_ptr` and `prop_count` own
 * JS_PROP_C_W_E data properties (atoms[0..prop_count-1] = vals[0..prop_count-1]).
 * Always consumes vals[0..prop_count-1].
 */
_Static_assert(sizeof(JSObject) % _Alignof(JSProperty) == 0,
               "JSObject size must be aligned for inline JSProperty");

static inline JSValue qjs_new_plain_object_from_shape(JSContext *ctx, JSShape *sh)
{
    JSRuntime *rt = ctx->rt;
    uint32_t prop_size = (uint32_t)sh->prop_size;
    size_t total = sizeof(JSObject) + sizeof(JSProperty) * prop_size;
    JSObject *p;

    js_trigger_gc(rt, total);
    if (likely(prop_size > 0 && prop_size <= QJS_INLINE_PROP_MAX)) {
        p = js_malloc(ctx, total);
        if (unlikely(!p)) {
            js_free_shape(rt, sh);
            return JS_EXCEPTION;
        }
        p->prop = (JSProperty *)(p + 1);
    } else {
        p = js_malloc(ctx, sizeof(JSObject));
        if (unlikely(!p)) {
            js_free_shape(rt, sh);
            return JS_EXCEPTION;
        }
        p->prop = js_malloc(ctx, sizeof(JSProperty) * prop_size);
        if (unlikely(!p->prop)) {
            js_free(ctx, p);
            js_free_shape(rt, sh);
            return JS_EXCEPTION;
        }
    }
    p->class_id = JS_CLASS_OBJECT;
    p->extensible = true;
    p->free_mark = 0;
    p->is_exotic = 0;
    p->fast_array = 0;
    p->is_constructor = 0;
    p->is_uncatchable_error = 0;
    p->tmp_mark = 0;
    p->is_HTMLDDA = 0;
    p->is_prototype = 0;
    p->aot_pinned = 0;
    p->first_weak_ref = NULL;
    p->u.opaque = NULL;
    p->shape = sh;
    JS_REF_COUNT(p) = 1;
    add_gc_object(rt, &p->header, JS_GC_OBJ_TYPE_JS_OBJECT);
    return JS_MKPTR(JS_TAG_OBJECT, p);
}

QJS_AOT_EXPORT JSValue qjs_rt_new_shape_obj(JSContext *ctx,
                                            uint32_t proto_ptr,
                                            int32_t prop_count,
                                            const uint32_t *atoms,
                                            JSValue *vals)
{
    JSRuntime *rt = ctx->rt;
    JSObject *proto = (JSObject *)(uintptr_t)proto_ptr;
    JSShape *sh = qjs_find_final_shape(rt, proto, prop_count, atoms);
    if (likely(sh != NULL)) {
        js_dup_shape(sh);
        JSValue obj = qjs_new_plain_object_from_shape(ctx, sh);
        if (unlikely(JS_IsException(obj))) {
            for (int32_t i = 0; i < prop_count; i++)
                JS_FreeValue(ctx, vals[i]);
            return JS_EXCEPTION;
        }
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        for (int32_t i = 0; i < prop_count; i++)
            p->prop[i].u.value = vals[i];
        return obj;
    }
    JSValue obj = JS_NewObjectProtoClass(
        ctx, JS_MKPTR(JS_TAG_OBJECT, proto), JS_CLASS_OBJECT);
    if (unlikely(JS_IsException(obj))) {
        for (int32_t i = 0; i < prop_count; i++)
            JS_FreeValue(ctx, vals[i]);
        return JS_EXCEPTION;
    }
    for (int32_t i = 0; i < prop_count; i++) {
        if (unlikely(JS_DefinePropertyValue(ctx, obj, (JSAtom)atoms[i],
                                            vals[i], JS_PROP_C_W_E | JS_PROP_THROW) < 0)) {
            for (int32_t j = i + 1; j < prop_count; j++)
                JS_FreeValue(ctx, vals[j]);
            JS_FreeValue(ctx, obj);
            return JS_EXCEPTION;
        }
    }
    qjs_keep_shape(rt, JS_VALUE_GET_OBJ(obj)->shape);
    return obj;
}

/*
 * Fused object literal allocator. Allocates a plain JS_CLASS_OBJECT with
 * prototype Object.prototype and final hashed shape for distinct non-index
 * own data properties atoms[0..prop_count-1], initialized to JS_UNDEFINED so
 * subsequent inline Wasm OpDefineField stores populate prop[0..prop_count-1]
 * directly without shape transitions or reallocations.
 *
 * Uses ic->e[0] (zero GC references) to cache the precomputed shape_hash
 * keyed on Object.prototype pointer.
 */
QJS_AOT_EXPORT JSValue qjs_rt_new_lit_obj(JSContext *ctx,
                                          uint32_t ic,
                                          int32_t prop_count,
                                          const uint32_t *atoms)
{
    if (unlikely(prop_count <= 0 || prop_count > QJS_INLINE_PROP_MAX || !atoms))
        return JS_ThrowInternalError(ctx, "invalid object literal prop count %d", prop_count);

    JSRuntime *rt = ctx->rt;
    JSObject *proto = JS_VALUE_GET_OBJ(ctx->class_proto[JS_CLASS_OBJECT]);
    uint32_t proto_ptr = (uint32_t)(uintptr_t)proto;
    QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
    uint32_t h;

    if (likely(slot != NULL && slot->e[0].shape_id == 1 &&
               slot->e[0].holder_ptr == proto_ptr)) {
        h = slot->e[0].slot_offset;
    } else {
        h = shape_initial_hash(proto);
        for (int32_t i = 0; i < prop_count; i++)
            h = shape_hash(rt, h, (JSAtom)atoms[i], JS_PROP_C_W_E);
        if (slot != NULL) {
            slot->e[0].shape_id = 1;
            slot->e[0].slot_offset = h;
            slot->e[0].proto_epoch = 0;
            slot->e[0].holder_ptr = proto_ptr;
        }
    }

    JSShape *sh = qjs_find_final_shape_hashed(rt, proto, h, prop_count, atoms);
    if (likely(sh != NULL)) {
        js_dup_shape(sh);
        JSValue obj = qjs_new_plain_object_from_shape(ctx, sh);
        if (unlikely(JS_IsException(obj)))
            return JS_EXCEPTION;
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        for (int32_t i = 0; i < prop_count; i++)
            p->prop[i].u.value = JS_UNDEFINED;
        return obj;
    }

    JSValue obj = JS_NewObjectProtoClass(
        ctx, JS_MKPTR(JS_TAG_OBJECT, proto), JS_CLASS_OBJECT);
    if (unlikely(JS_IsException(obj)))
        return JS_EXCEPTION;
    for (int32_t i = 0; i < prop_count; i++) {
        if (unlikely(JS_DefinePropertyValue(ctx, obj, (JSAtom)atoms[i],
                                            JS_UNDEFINED,
                                            JS_PROP_C_W_E | JS_PROP_THROW) < 0)) {
            JS_FreeValue(ctx, obj);
            return JS_EXCEPTION;
        }
    }
    qjs_keep_shape(rt, JS_VALUE_GET_OBJ(obj)->shape);
    return obj;
}

/*
 * Recognizes the Prototype.js / ES5 delegated constructor wrapper pattern:
 *   function() { this.<method>.apply(this, arguments); }
 * Returns true and sets *out_atom to <method> iff bytecode matches exactly.
 */
static bool qjs_is_delegated_apply_ctor(const JSFunctionBytecode *b,
                                        JSAtom *out_atom,
                                        uint8_t *out_call_pc_off)
{
    if (b->arg_count != 0 || b->var_count != 2 || b->var_ref_count != 0 ||
        b->closure_var_count != 0 || b->is_derived_class_constructor ||
        b->byte_code_len < 21 || b->byte_code_len > 23) {
        return false;
    }
    const uint8_t *bc = b->byte_code_buf;
    if (bc[0] != OP_push_this ||
        bc[1] != OP_put_loc0 ||
        bc[2] != OP_special_object ||
        (bc[3] != OP_SPECIAL_OBJECT_ARGUMENTS &&
         bc[3] != OP_SPECIAL_OBJECT_MAPPED_ARGUMENTS) ||
        bc[4] != OP_put_loc1 ||
        bc[5] != OP_get_loc0 ||
        bc[6] != OP_get_field ||
        bc[11] != OP_get_field2 ||
        get_u32(bc + 12) != JS_ATOM_apply) {
        return false;
    }
    int pos;
    if (bc[16] == OP_get_loc0_loc1) {
        pos = 17;
    } else if (bc[16] == OP_get_loc0 && bc[17] == OP_get_loc1) {
        pos = 18;
    } else {
        return false;
    }
    if (pos + 4 > b->byte_code_len ||
        bc[pos] != OP_call_method ||
        get_u16(bc + pos + 1) != 2) {
        return false;
    }
    uint8_t call_pc_off = (uint8_t)(pos + 1);
    pos += 3;
    if (pos < b->byte_code_len && bc[pos] == OP_drop)
        pos++;
    if (pos + 1 != b->byte_code_len || bc[pos] != OP_return_undef)
        return false;
    *out_atom = (JSAtom)get_u32(bc + 7);
    *out_call_pc_off = call_pc_off;
    return true;
}

static bool qjs_resolve_delegated_init(JSContext *ctx, JSObject *proto,
                                       JSAtom init_atom,
                                       JSObject **out_holder,
                                       uint32_t *out_init_off,
                                       JSValue *out_init_fn,
                                       JSObject **out_fn_proto,
                                       uint32_t *out_apply_off,
                                       JSObject **out_apply_fn)
{
    JSValue init_val = JS_UNDEFINED;
    JSObject *holder = NULL;
    uint32_t init_off = 0;
    for (JSObject *cur = proto; cur != NULL; cur = cur->shape->proto) {
        if (unlikely(cur->is_exotic))
            return false;
        JSProperty *pr;
        JSShapeProperty *prs = find_own_property(&pr, cur, init_atom);
        if (prs) {
            if (unlikely((prs->flags & JS_PROP_TMASK) != JS_PROP_NORMAL))
                return false;
            holder = cur;
            init_off = (uint32_t)((uintptr_t)pr - (uintptr_t)cur->prop);
            init_val = pr->u.value;
            break;
        }
    }
    if (!holder || JS_VALUE_GET_TAG(init_val) != JS_TAG_OBJECT)
        return false;
    JSObject *init_p = JS_VALUE_GET_OBJ(init_val);
    if (unlikely(init_p->class_id != JS_CLASS_BYTECODE_FUNCTION ||
                 init_p->is_exotic || init_p->shape->shape_id == 0))
        return false;
    if (unlikely(JS_VALUE_GET_TAG(ctx->function_proto) != JS_TAG_OBJECT))
        return false;
    JSObject *fn_proto = JS_VALUE_GET_OBJ(ctx->function_proto);
    if (unlikely(init_p->shape->proto != fn_proto || fn_proto->is_exotic))
        return false;
    JSProperty *pr;
    if (unlikely(find_own_property(&pr, init_p, JS_ATOM_apply) != NULL))
        return false;
    JSShapeProperty *aprs = find_own_property(&pr, fn_proto, JS_ATOM_apply);
    if (unlikely(!aprs || (aprs->flags & JS_PROP_TMASK) != JS_PROP_NORMAL ||
                 JS_VALUE_GET_TAG(pr->u.value) != JS_TAG_OBJECT))
        return false;
    JSObject *ap = JS_VALUE_GET_OBJ(pr->u.value);
    if (unlikely(ap->class_id != JS_CLASS_C_FUNCTION ||
                 ap->u.cfunc.cproto != JS_CFUNC_generic_magic ||
                 ap->u.cfunc.magic != 0 ||
                 ap->u.cfunc.c_function.generic_magic != js_function_apply))
        return false;
    *out_holder = holder;
    *out_init_off = init_off;
    *out_init_fn = init_val;
    *out_fn_proto = fn_proto;
    *out_apply_off = (uint32_t)((uintptr_t)pr - (uintptr_t)fn_proto->prop);
    *out_apply_fn = ap;
    return true;
}

static bool qjs_decode_non_rc_const(const JSFunctionBytecode *b,
                                    const uint8_t *bc, int pc, int len,
                                    JSValue *out_val, int *out_sz)
{
    uint8_t op = bc[pc];
    const JSOpCode *oi = &short_opcode_info(op);
    int sz = oi->size;
    if (sz <= 0 || pc + sz > len)
        return false;
    JSValue v;
    switch (op) {
    case OP_push_minus1: v = js_int32(-1); break;
    case OP_push_0:      v = js_int32(0); break;
    case OP_push_1:      v = js_int32(1); break;
    case OP_push_2:      v = js_int32(2); break;
    case OP_push_3:      v = js_int32(3); break;
    case OP_push_4:      v = js_int32(4); break;
    case OP_push_5:      v = js_int32(5); break;
    case OP_push_6:      v = js_int32(6); break;
    case OP_push_7:      v = js_int32(7); break;
    case OP_push_i8:     v = js_int32((int8_t)bc[pc + 1]); break;
    case OP_push_i16:    v = js_int32((int16_t)get_u16(bc + pc + 1)); break;
    case OP_push_i32:    v = js_int32((int32_t)get_u32(bc + pc + 1)); break;
    case OP_undefined:   v = JS_UNDEFINED; break;
    case OP_null:        v = JS_NULL; break;
    case OP_push_false:  v = JS_FALSE; break;
    case OP_push_true:   v = JS_TRUE; break;
    case OP_push_const8:
        if ((int)bc[pc + 1] >= b->cpool_count)
            return false;
        v = b->cpool[bc[pc + 1]];
        if (JS_VALUE_HAS_REF_COUNT(v))
            return false;
        break;
    case OP_push_const:
        if ((int)get_u32(bc + pc + 1) >= b->cpool_count)
            return false;
        v = b->cpool[get_u32(bc + pc + 1)];
        if (JS_VALUE_HAS_REF_COUNT(v))
            return false;
        break;
    default:
        return false;
    }
    *out_val = v;
    *out_sz = sz;
    return true;
}

static bool qjs_decode_get_arg(const uint8_t *bc, int pc, int len,
                               uint8_t *out_arg, int *out_sz)
{
    uint8_t op = bc[pc];
    switch (op) {
    case OP_get_arg0: *out_arg = 0; *out_sz = 1; return true;
    case OP_get_arg1: *out_arg = 1; *out_sz = 1; return true;
    case OP_get_arg2: *out_arg = 2; *out_sz = 1; return true;
    case OP_get_arg3: *out_arg = 3; *out_sz = 1; return true;
    case OP_get_arg:
        if (pc + 3 > len || get_u16(bc + pc + 1) > 7)
            return false;
        *out_arg = (uint8_t)get_u16(bc + pc + 1);
        *out_sz = 3;
        return true;
    default:
        return false;
    }
}

static bool qjs_decode_put_arg(const uint8_t *bc, int pc, int len,
                               uint8_t *out_arg, int *out_sz)
{
    uint8_t op = bc[pc];
    switch (op) {
    case OP_put_arg0: *out_arg = 0; *out_sz = 1; return true;
    case OP_put_arg1: *out_arg = 1; *out_sz = 1; return true;
    case OP_put_arg2: *out_arg = 2; *out_sz = 1; return true;
    case OP_put_arg3: *out_arg = 3; *out_sz = 1; return true;
    case OP_put_arg:
        if (pc + 3 > len || get_u16(bc + pc + 1) > 7)
            return false;
        *out_arg = (uint8_t)get_u16(bc + pc + 1);
        *out_sz = 3;
        return true;
    default:
        return false;
    }
}

/*
 * Recognizes direct-fill property initializers of the form:
 *   [optional prefix: `if (!arg_j) arg_j = const_c;`]
 *   repeated 1..8 times:
 *     this.p = const_c;
 *     this.p = arg_j;
 *     this.p = arg_j ? arg_j : const_c;
 *     this.p = arg_j || const_c;
 *   return undefined;
 * Allows qjs_rt_call_ctor to allocate the final shape and fill all properties
 * in C without entering JS_CallInternal / qjs_aot_dispatch.
 */
static bool qjs_bc_extract_direct_fill(const JSFunctionBytecode *b,
                                       JSObject *proto,
                                       QJSCtorCacheEntry *e)
{
    int len = b->byte_code_len;
    if (b->var_ref_count != 0 || b->closure_var_count != 0 ||
        b->is_derived_class_constructor || len < 8 || len > 128) {
        return false;
    }
    const uint8_t *bc = b->byte_code_buf;
    if (bc[0] != OP_push_this || bc[1] != OP_put_loc0)
        return false;

    bool arg_has_def[8] = { false };
    JSValue arg_def[8];
    int pc = 2;

    /* Optional prefix: `if (!a_j) a_j = const_c;` */
    while (pc < len) {
        uint8_t a0, a1;
        int s0, s1, sc;
        JSValue cval;
        if (!qjs_decode_get_arg(bc, pc, len, &a0, &s0))
            break;
        int p1 = pc + s0;
        if (p1 + 2 > len || bc[p1] != OP_if_true8)
            break;
        int target = p1 + 1 + (int8_t)bc[p1 + 1];
        int p2 = p1 + 2;
        if (!qjs_decode_non_rc_const(b, bc, p2, len, &cval, &sc))
            return false;
        int p3 = p2 + sc;
        if (!qjs_decode_put_arg(bc, p3, len, &a1, &s1) || a1 != a0)
            return false;
        if (p3 + s1 != target)
            return false;
        if (arg_has_def[a0])
            return false;
        arg_has_def[a0] = true;
        arg_def[a0] = cval;
        pc = target;
    }

    uint8_t n = 0;
    while (pc < len && bc[pc] != OP_return_undef) {
        if (n >= QJS_CTOR_SHAPE_MAX_PROPS)
            return false;
        if (bc[pc] != OP_get_loc0)
            return false;
        pc++;

        uint8_t a0, a1;
        int s0, s1, sc;
        JSValue cval;
        uint8_t skind = 0;
        uint8_t sarg = 0;
        JSValue sconst = JS_UNDEFINED;

        if (qjs_decode_non_rc_const(b, bc, pc, len, &cval, &sc)) {
            skind = QJS_CTOR_SRC_CONST;
            sconst = cval;
            pc += sc;
        } else if (qjs_decode_get_arg(bc, pc, len, &a0, &s0)) {
            int p1 = pc + s0;
            if (p1 < len && bc[p1] == OP_put_field) {
                if (arg_has_def[a0]) {
                    skind = QJS_CTOR_SRC_ARG_OR_CONST;
                    sarg = a0;
                    sconst = arg_def[a0];
                } else {
                    skind = QJS_CTOR_SRC_ARG;
                    sarg = a0;
                }
                pc = p1;
            } else if (!arg_has_def[a0] && p1 + 2 < len && bc[p1] == OP_if_false8) {
                /* `a0 ? a0 : const_c` */
                int l_else = p1 + 1 + (int8_t)bc[p1 + 1];
                int p2 = p1 + 2;
                if (!qjs_decode_get_arg(bc, p2, len, &a1, &s1) || a1 != a0)
                    return false;
                int p3 = p2 + s1;
                if (p3 + 2 > len || bc[p3] != OP_goto8)
                    return false;
                int l_end = p3 + 1 + (int8_t)bc[p3 + 1];
                if (p3 + 2 != l_else)
                    return false;
                if (!qjs_decode_non_rc_const(b, bc, l_else, len, &cval, &sc))
                    return false;
                if (l_else + sc != l_end)
                    return false;
                skind = QJS_CTOR_SRC_ARG_OR_CONST;
                sarg = a0;
                sconst = cval;
                pc = l_end;
            } else if (!arg_has_def[a0] && p1 + 3 < len && bc[p1] == OP_dup && bc[p1 + 1] == OP_if_true8) {
                /* `a0 || const_c` */
                int l_end = (p1 + 1) + 1 + (int8_t)bc[p1 + 2];
                int p2 = p1 + 3;
                if (p2 >= len || bc[p2] != OP_drop)
                    return false;
                if (!qjs_decode_non_rc_const(b, bc, p2 + 1, len, &cval, &sc))
                    return false;
                if (p2 + 1 + sc != l_end)
                    return false;
                skind = QJS_CTOR_SRC_ARG_OR_CONST;
                sarg = a0;
                sconst = cval;
                pc = l_end;
            } else {
                return false;
            }
        } else {
            return false;
        }

        if (pc + 5 > len || bc[pc] != OP_put_field)
            return false;
        JSAtom atom = (JSAtom)get_u32(bc + pc + 1);
        if (__JS_AtomIsTaggedInt(atom) ||
            !qjs_proto_chain_allows_create(proto, atom)) {
            return false;
        }
        for (uint8_t k = 0; k < n; k++) {
            if (e->atoms[k] == (uint32_t)atom)
                return false;
        }
        e->atoms[n] = (uint32_t)atom;
        e->src_kind[n] = skind;
        e->src_arg[n] = sarg;
        e->src_const[n] = sconst;
        n++;
        pc += 5;
    }

    if (n == 0 || pc + 1 != len || bc[pc] != OP_return_undef)
        return false;
    e->prop_count = n;
    return true;
}

static inline bool qjs_ctor_val_truthy(JSContext *ctx, JSValueConst v)
{
    int tag = JS_VALUE_GET_TAG(v);
    if (likely(tag == JS_TAG_INT))
        return JS_VALUE_GET_INT(v) != 0;
    if (likely(JS_TAG_IS_FLOAT64(tag))) {
        double d = JS_VALUE_GET_FLOAT64(v);
        return d != 0.0 && d == d;
    }
    if (tag == JS_TAG_OBJECT) {
        JSObject *p = JS_VALUE_GET_OBJ(v);
        if (likely(!p->is_HTMLDDA))
            return true;
    }
    if (tag == JS_TAG_NULL || tag == JS_TAG_UNDEFINED)
        return false;
    if (tag == JS_TAG_BOOL)
        return JS_VALUE_GET_BOOL(v) != 0;
    return JS_ToBool(ctx, v) > 0;
}

static JSValue qjs_exec_direct_fill_ctor(JSContext *ctx,
                                         const QJSCtorCacheEntry *e,
                                         int32_t argc, JSValueConst *argv)
{
    JSRuntime *rt = ctx->rt;
    JSObject *proto = (JSObject *)e->proto;
    int32_t n = (int32_t)e->prop_count;
    JSShape *sh = qjs_find_final_shape_hashed(rt, proto, e->shape_hash, n, e->atoms);
    if (likely(sh != NULL)) {
        js_dup_shape(sh);
        JSValue obj = qjs_new_plain_object_from_shape(ctx, sh);
        if (unlikely(JS_IsException(obj)))
            return JS_EXCEPTION;
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        for (int32_t i = 0; i < n; i++) {
            JSValue v;
            uint8_t k = e->src_kind[i];
            if (k == QJS_CTOR_SRC_CONST) {
                v = e->src_const[i];
            } else {
                uint8_t a = e->src_arg[i];
                JSValueConst av = (int32_t)a < argc ? argv[a] : JS_UNDEFINED;
                if (k == QJS_CTOR_SRC_ARG_OR_CONST && !qjs_ctor_val_truthy(ctx, av))
                    v = e->src_const[i];
                else
                    v = js_dup(av);
            }
            p->prop[i].u.value = v;
        }
        return obj;
    }
    JSValue vals[QJS_CTOR_SHAPE_MAX_PROPS];
    for (int32_t i = 0; i < n; i++) {
        uint8_t k = e->src_kind[i];
        if (k == QJS_CTOR_SRC_CONST) {
            vals[i] = e->src_const[i];
        } else {
            uint8_t a = e->src_arg[i];
            JSValueConst av = (int32_t)a < argc ? argv[a] : JS_UNDEFINED;
            if (k == QJS_CTOR_SRC_ARG_OR_CONST && !qjs_ctor_val_truthy(ctx, av))
                vals[i] = e->src_const[i];
            else
                vals[i] = js_dup(av);
        }
    }
    return qjs_rt_new_shape_obj(ctx, (uint32_t)(uintptr_t)proto, n, e->atoms, vals);
}

static bool qjs_ctor_cache_hit(const QJSCtorCacheEntry *e, JSRuntime *rt,
                               JSObject *fn_p, uint32_t epoch)
{
    if (unlikely(e->mode == QJS_CTOR_MODE_EMPTY ||
                 e->rt != (uintptr_t)rt ||
                 e->fn_obj != (uintptr_t)fn_p ||
                 e->proto_epoch != epoch ||
                 fn_p->u.func.function_bytecode != (JSFunctionBytecode *)e->orig_bc ||
                 fn_p->shape->shape_id != e->fn_shape_id)) {
        return false;
    }
    JSValue cur_proto = *(const JSValue *)((const uint8_t *)fn_p->prop + e->proto_slot_off);
    if (unlikely(cur_proto != JS_MKPTR(JS_TAG_OBJECT, (JSObject *)e->proto)))
        return false;
    if (e->delegated) {
        JSObject *ih = (JSObject *)e->init_holder;
        JSValue cur_init = *(const JSValue *)((const uint8_t *)ih->prop + e->init_slot_off);
        if (unlikely(cur_init != JS_MKPTR(JS_TAG_OBJECT, (JSObject *)e->init_fn)))
            return false;
        JSObject *ifp = (JSObject *)e->init_fn;
        if (unlikely(ifp->shape->shape_id != e->init_shape_id ||
                     ifp->class_id != JS_CLASS_BYTECODE_FUNCTION ||
                     ifp->u.func.function_bytecode != (JSFunctionBytecode *)e->init_bc))
            return false;
        JSObject *fp = (JSObject *)e->fn_proto;
        JSValue cur_apply = *(const JSValue *)((const uint8_t *)fp->prop + e->apply_slot_off);
        if (unlikely(cur_apply != JS_MKPTR(JS_TAG_OBJECT, (JSObject *)e->apply_fn)))
            return false;
        JSObject *ap = (JSObject *)e->apply_fn;
        if (unlikely(ap->class_id != JS_CLASS_C_FUNCTION ||
                     ap->u.cfunc.cproto != JS_CFUNC_generic_magic ||
                     ap->u.cfunc.magic != 0 ||
                     ap->u.cfunc.c_function.generic_magic != js_function_apply)) {
            return false;
        }
    }
    return true;
}

static void qjs_ctor_cache_populate(JSContext *ctx, QJSCtorCacheEntry *e,
                                    JSObject *fn_p, JSFunctionBytecode *b,
                                    uint32_t epoch)
{
    JSRuntime *rt = ctx->rt;
    JSProperty *pr;
    JSShapeProperty *prs = find_own_property(&pr, fn_p, JS_ATOM_prototype);
    if (unlikely(!prs || (prs->flags & JS_PROP_TMASK) != JS_PROP_NORMAL ||
                 JS_VALUE_GET_TAG(pr->u.value) != JS_TAG_OBJECT ||
                 fn_p->shape->shape_id == 0)) {
        e->mode = QJS_CTOR_MODE_EMPTY;
        return;
    }

    JSObject *proto = JS_VALUE_GET_OBJ(pr->u.value);
    proto->is_prototype = 1;

    e->rt = (uintptr_t)rt;
    e->fn_obj = (uintptr_t)fn_p;
    e->orig_bc = (uintptr_t)b;
    e->proto = (uintptr_t)proto;
    e->proto_epoch = epoch;
    e->fn_shape_id = fn_p->shape->shape_id;
    e->proto_slot_off = (uint32_t)((uintptr_t)pr - (uintptr_t)fn_p->prop);
    e->delegated = 0;
    e->prop_count = 0;

    JSFunctionBytecode *target_b = b;
    JSAtom init_atom;
    uint8_t call_pc_off = 0;
    JSObject *init_holder = NULL, *fn_proto = NULL, *apply_fn = NULL;
    uint32_t init_off = 0, apply_off = 0;
    JSValue init_fn_val = JS_UNDEFINED;

    if (qjs_is_delegated_apply_ctor(b, &init_atom, &call_pc_off) &&
        qjs_resolve_delegated_init(ctx, proto, init_atom,
                                   &init_holder, &init_off, &init_fn_val,
                                   &fn_proto, &apply_off, &apply_fn)) {
        JSObject *init_p = JS_VALUE_GET_OBJ(init_fn_val);
        init_holder->is_prototype = 1;
        fn_proto->is_prototype = 1;
        e->delegated = 1;
        e->call_pc_off = call_pc_off;
        e->init_holder = (uintptr_t)init_holder;
        e->init_slot_off = init_off;
        e->init_fn = (uintptr_t)init_p;
        e->init_shape_id = init_p->shape->shape_id;
        e->fn_proto = (uintptr_t)fn_proto;
        e->apply_slot_off = apply_off;
        e->apply_fn = (uintptr_t)apply_fn;
        target_b = init_p->u.func.function_bytecode;
        target_b->aot_inlined |= QJS_AOT_BC_CTOR;
    }

    e->init_bc = (uintptr_t)target_b;
    b->aot_inlined |= QJS_AOT_BC_CTOR;

    if (qjs_bc_extract_direct_fill(target_b, proto, e)) {
        uint32_t h = shape_initial_hash(proto);
        for (uint8_t i = 0; i < e->prop_count; i++)
            h = shape_hash(rt, h, (JSAtom)e->atoms[i], JS_PROP_C_W_E);
        e->shape_hash = h;
        e->mode = QJS_CTOR_MODE_DIRECT_FILL;
    } else if (e->delegated) {
        e->mode = QJS_CTOR_MODE_DELEGATED;
    } else {
        e->mode = QJS_CTOR_MODE_SLOW;
    }
}

#define QJS_CTOR_FLAG_DIRECT_FILL_ONLY 0x40000000

QJS_AOT_EXPORT JSValue qjs_rt_call_ctor(JSContext *ctx, JSValue fn,
                                        JSValue new_target, int32_t argc,
                                        JSValue *argv)
{
    bool direct_fill_only = (argc & QJS_CTOR_FLAG_DIRECT_FILL_ONLY) != 0;
    if (direct_fill_only)
        argc &= ~QJS_CTOR_FLAG_DIRECT_FILL_ONLY;

    JSValue ret;
    if (likely(fn == new_target && JS_VALUE_GET_TAG(fn) == JS_TAG_OBJECT)) {
        /* This realm's intrinsic Array has a fixed .prototype, also used
         * by JS_NewArray. Keep the constructor entry interrupt check. */
        if (argc == 0 && !direct_fill_only && fn == ctx->array_ctor) {
            ret = js_poll_interrupts(ctx) ? JS_EXCEPTION : JS_NewArray(ctx);
            goto done;
        }
        JSObject *p = JS_VALUE_GET_OBJ(fn);
        if (likely(p->class_id == JS_CLASS_BYTECODE_FUNCTION &&
                   p->is_constructor && !p->is_exotic)) {
            JSFunctionBytecode *b = p->u.func.function_bytecode;
            if (likely(!b->is_derived_class_constructor)) {
                if (direct_fill_only) {
                    /* Avoid invoking interrupt handler or arbitrary JS without
                     * the inlined callee's JSStackFrame; bail out cleanly to
                     * Tier 1 instead (borrowing all operands on decline). */
                    if (unlikely(ctx->interrupt_counter <= 1))
                        return JS_UNINITIALIZED;
                } else if (unlikely(js_poll_interrupts(ctx))) {
                    ret = JS_EXCEPTION;
                    goto done;
                }
                JSRuntime *rt = ctx->rt;
                uint32_t epoch = rt->proto_epoch;
                if (unlikely(epoch == 0)) {
                    rt->proto_epoch = 1;
                    epoch = 1;
                }
                uint32_t base = qjs_ctor_cache_set(p) * QJS_CTOR_CACHE_WAYS;
                QJSCtorCacheEntry *e0 = &qjs_ctor_cache[base];
                QJSCtorCacheEntry *e1 = &qjs_ctor_cache[base + 1];
                QJSCtorCacheEntry *e = NULL;
                if (likely(qjs_ctor_cache_hit(e0, rt, p, epoch))) {
                    e = e0;
                } else if (likely(qjs_ctor_cache_hit(e1, rt, p, epoch))) {
                    e = e1;
                } else {
                    if (e0->mode == QJS_CTOR_MODE_EMPTY ||
                        e0->rt != (uintptr_t)rt ||
                        e0->proto_epoch != epoch) {
                        e = e0;
                    } else if (e1->mode == QJS_CTOR_MODE_EMPTY ||
                               e1->rt != (uintptr_t)rt ||
                               e1->proto_epoch != epoch) {
                        e = e1;
                    } else {
                        *e1 = *e0;
                        e = e0;
                    }
                    qjs_ctor_cache_populate(ctx, e, p, b, epoch);
                    if (unlikely(e->mode == QJS_CTOR_MODE_EMPTY)) {
                        if (direct_fill_only)
                            return JS_UNINITIALIZED;
                        goto slow_ctor;
                    }
                }
                if (likely(e->mode == QJS_CTOR_MODE_DIRECT_FILL)) {
                    if (direct_fill_only)
                        ctx->interrupt_counter--;
                    ret = qjs_exec_direct_fill_ctor(ctx, e, argc, (JSValueConst *)argv);
                    goto done;
                }
                if (direct_fill_only)
                    return JS_UNINITIALIZED;
                if (e->mode == QJS_CTOR_MODE_DELEGATED) {
                    JSValue obj = JS_NewObjectProtoClass(
                        ctx, JS_MKPTR(JS_TAG_OBJECT, (JSObject *)e->proto),
                        JS_CLASS_OBJECT);
                    if (unlikely(JS_IsException(obj))) {
                        ret = JS_EXCEPTION;
                        goto done;
                    }
                    /* Push wrapper + Function.prototype.apply frames so
                     * Error.stack matches the interpreter bit-for-bit if
                     * initialize() throws. */
                    JSStackFrame sf, sf_apply;
                    sf.prev_frame = rt->current_stack_frame;
                    sf.cur_func = fn;
                    sf.arg_buf = argv;
                    sf.var_buf = NULL;
                    sf.var_refs = NULL;
                    sf.cur_pc = b->byte_code_buf + e->call_pc_off;
                    sf.var_ref_count = 0;
                    sf.arg_count = (uint16_t)argc;
                    sf.is_strict_mode = b->is_strict_mode;
                    sf.is_constructor = 1;
                    sf.cur_sp = NULL;
                    sf.cur_gc_obj = NULL;
                    sf_apply.prev_frame = &sf;
                    sf_apply.cur_func = JS_MKPTR(JS_TAG_OBJECT, (JSObject *)e->apply_fn);
                    sf_apply.arg_buf = NULL;
                    sf_apply.var_buf = NULL;
                    sf_apply.var_refs = NULL;
                    sf_apply.cur_pc = NULL;
                    sf_apply.var_ref_count = 0;
                    sf_apply.arg_count = 0;
                    sf_apply.is_strict_mode = 0;
                    sf_apply.is_constructor = 0;
                    sf_apply.cur_sp = NULL;
                    sf_apply.cur_gc_obj = NULL;
                    rt->current_stack_frame = &sf_apply;
                    JSValue call_ret = JS_CallInternal(
                        ctx, JS_MKPTR(JS_TAG_OBJECT, (JSObject *)e->init_fn),
                        obj, JS_UNDEFINED, argc, (JSValueConst *)argv, 0);
                    rt->current_stack_frame = sf.prev_frame;
                    if (unlikely(JS_IsException(call_ret))) {
                        JS_FreeValue(ctx, obj);
                        ret = JS_EXCEPTION;
                    } else {
                        JS_FreeValue(ctx, call_ret);
                        ret = obj;
                    }
                    goto done;
                }
                /* Direct non-simple constructor: still skip JS_GetProperty(prototype). */
                JSValue obj = JS_NewObjectProtoClass(
                    ctx, JS_MKPTR(JS_TAG_OBJECT, (JSObject *)e->proto),
                    JS_CLASS_OBJECT);
                if (unlikely(JS_IsException(obj))) {
                    ret = JS_EXCEPTION;
                    goto done;
                }
                JSValue call_ret = JS_CallInternal(
                    ctx, fn, obj, new_target, argc,
                    (JSValueConst *)argv, JS_CALL_FLAG_CONSTRUCTOR);
                if (JS_VALUE_GET_TAG(call_ret) == JS_TAG_OBJECT ||
                    JS_IsException(call_ret)) {
                    JS_FreeValue(ctx, obj);
                    ret = call_ret;
                } else {
                    JS_FreeValue(ctx, call_ret);
                    ret = obj;
                }
                goto done;
            }
        }
    }
slow_ctor:
    if (direct_fill_only)
        return JS_UNINITIALIZED;
    ret = JS_CallConstructorInternal(ctx, fn, new_target, argc,
                                     (JSValueConst *)argv, 0);
done:
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, new_target);
    for (int32_t i = 0; i < argc; i++)
        JS_FreeValue(ctx, argv[i]);
    return ret;
}

