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

#define QJS_AOT_IC_MEGAMORPHIC 0xFFFFFFFFu
#define QJS_AOT_PROP_IC_SIZE   ((uint32_t)sizeof(QJSAOTPropIC))

static void qjs_clear_ctor_cache(void);

static void qjs_invalidate_all_aot_ics(JSRuntime *rt)
{
    qjs_clear_ctor_cache();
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

#define QJS_SHAPE_ID_CACHE_SETS  128u
#define QJS_SHAPE_ID_CACHE_WAYS  2u
#define QJS_SHAPE_ID_CACHE_TOTAL (QJS_SHAPE_ID_CACHE_SETS * QJS_SHAPE_ID_CACHE_WAYS)
#define QJS_SHAPE_ID_CACHE_MAX_PROPS 16u

/*
 * Fixed-size, zero-GC-reference cache mapping recently freed hashed JSShape
 * layouts back to their original shape_id. Keeps shape_ids stable across GC
 * cycles when all short-lived instances of a class are collected and then
 * recreated, preventing both Tier 1 IC megamorphization and Tier 1.5 guard
 * misses. Entries are invalidated immediately whenever their prototype object
 * is freed or any referenced JSAtom is freed, preserving strict ABA safety.
 */
typedef struct QJSShapeIDCacheEntry {
    uint32_t shape_id;
    uint32_t hash;
    uint32_t proto;
    uint16_t prop_count;
    uint8_t  flags[QJS_SHAPE_ID_CACHE_MAX_PROPS];
    uint32_t atoms[QJS_SHAPE_ID_CACHE_MAX_PROPS];
} QJSShapeIDCacheEntry;

static void qjs_clear_shape_id_cache(JSRuntime *rt)
{
    if (rt && rt->aot_shape_id_cache) {
        memset(rt->aot_shape_id_cache, 0,
               QJS_SHAPE_ID_CACHE_TOTAL * sizeof(QJSShapeIDCacheEntry));
    }
}

static void qjs_free_shape_id_cache(JSRuntime *rt)
{
    qjs_clear_ctor_cache();
    if (rt && rt->aot_shape_id_cache) {
        free(rt->aot_shape_id_cache);
        rt->aot_shape_id_cache = NULL;
    }
}

static void qjs_invalidate_shape_id_proto(JSRuntime *rt, JSObject *proto)
{
    if (!rt || !rt->aot_shape_id_cache || !proto)
        return;
    uint32_t ptr = (uint32_t)(uintptr_t)proto;
    QJSShapeIDCacheEntry *entries = (QJSShapeIDCacheEntry *)rt->aot_shape_id_cache;
    for (uint32_t i = 0; i < QJS_SHAPE_ID_CACHE_TOTAL; i++) {
        if (entries[i].shape_id != 0 && entries[i].proto == ptr)
            entries[i].shape_id = 0;
    }
}

static void qjs_invalidate_shape_id_atom(JSRuntime *rt, uint32_t atom)
{
    if (!rt || !rt->aot_shape_id_cache || atom == 0)
        return;
    QJSShapeIDCacheEntry *entries = (QJSShapeIDCacheEntry *)rt->aot_shape_id_cache;
    for (uint32_t i = 0; i < QJS_SHAPE_ID_CACHE_TOTAL; i++) {
        uint16_t n = entries[i].prop_count;
        if (entries[i].shape_id == 0 || n == 0)
            continue;
        for (uint16_t k = 0; k < n; k++) {
            if (entries[i].atoms[k] == atom) {
                entries[i].shape_id = 0;
                break;
            }
        }
    }
}

static void qjs_cache_freed_shape_id(JSRuntime *rt, const JSShape *sh)
{
    if (!rt || rt->in_free || !sh || !sh->is_hashed ||
        sh->shape_id == 0 || sh->deleted_prop_count != 0 ||
        (uint32_t)sh->prop_count > QJS_SHAPE_ID_CACHE_MAX_PROPS) {
        return;
    }
    if (rt->next_shape_id >= 0xFFFFFFFEu)
        return;
    QJSShapeIDCacheEntry *entries = (QJSShapeIDCacheEntry *)rt->aot_shape_id_cache;
    if (!entries) {
        entries = (QJSShapeIDCacheEntry *)calloc(
            QJS_SHAPE_ID_CACHE_TOTAL, sizeof(QJSShapeIDCacheEntry));
        if (!entries)
            return;
        rt->aot_shape_id_cache = entries;
    }
    uint32_t base = (sh->hash & (QJS_SHAPE_ID_CACHE_SETS - 1u)) * QJS_SHAPE_ID_CACHE_WAYS;
    uint32_t slot = base;
    if (entries[base].shape_id != 0 && entries[base].shape_id != sh->shape_id) {
        if (entries[base + 1].shape_id == 0 || entries[base + 1].shape_id == sh->shape_id) {
            slot = base + 1;
        } else {
            entries[base + 1] = entries[base];
            slot = base;
        }
    }
    QJSShapeIDCacheEntry *e = &entries[slot];
    e->shape_id = sh->shape_id;
    e->hash = sh->hash;
    e->proto = (uint32_t)(uintptr_t)sh->proto;
    e->prop_count = (uint16_t)sh->prop_count;
    const JSShapeProperty *pr = get_shape_prop((JSShape *)sh);
    for (int k = 0; k < sh->prop_count; k++) {
        e->atoms[k] = pr[k].atom;
        e->flags[k] = pr[k].flags;
    }
}

static uint32_t qjs_lookup_cached_shape_id(JSRuntime *rt, const JSShape *sh)
{
    if (!rt || !rt->aot_shape_id_cache || !sh || !sh->is_hashed ||
        sh->deleted_prop_count != 0 ||
        (uint32_t)sh->prop_count > QJS_SHAPE_ID_CACHE_MAX_PROPS) {
        return 0;
    }
    QJSShapeIDCacheEntry *entries = (QJSShapeIDCacheEntry *)rt->aot_shape_id_cache;
    uint32_t base = (sh->hash & (QJS_SHAPE_ID_CACHE_SETS - 1u)) * QJS_SHAPE_ID_CACHE_WAYS;
    uint32_t proto = (uint32_t)(uintptr_t)sh->proto;
    uint16_t n = (uint16_t)sh->prop_count;
    const JSShapeProperty *pr = get_shape_prop((JSShape *)sh);
    for (uint32_t w = 0; w < QJS_SHAPE_ID_CACHE_WAYS; w++) {
        QJSShapeIDCacheEntry *e = &entries[base + w];
        if (e->shape_id == 0 || e->hash != sh->hash ||
            e->proto != proto || e->prop_count != n) {
            continue;
        }
        bool match = true;
        for (uint16_t k = 0; k < n; k++) {
            if (e->atoms[k] != pr[k].atom || e->flags[k] != pr[k].flags) {
                match = false;
                break;
            }
        }
        if (match)
            return e->shape_id;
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

static uint32_t qjs_assign_shape_id(JSRuntime *rt, const JSShape *sh)
{
    uint32_t cached = qjs_lookup_cached_shape_id(rt, sh);
    if (cached != 0)
        return cached;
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
    return p->class_id == JS_CLASS_ARRAY && !__JS_AtomIsTaggedInt(atom);
}

/* Dispatches a bytecode function with aot_slot != 0 via Wasm call_indirect. */
static JSValue qjs_aot_dispatch(JSFunctionBytecode *b, JSValueConst func_obj,
                                JSValueConst this_obj, JSValueConst new_target,
                                int argc, JSValueConst *argv, int flags)
{
    JSContext *ctx = b->realm;
    JSRuntime *rt = ctx->rt;
    JSStackFrame sf;
    JSValue prev_nt, ret;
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

    ret = ((JSAOTFunc)(uintptr_t)b->aot_slot)(
        ctx, func_obj, this_obj, argc, argv, b->aot_ic);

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

#define QJS_ABI_CURRENT_VERSION 1u

enum {
    QJS_ABI_VERSION                = 0,
    QJS_ABI_FIELD_COUNT            = 1,
    QJS_ABI_HASH_LO                = 2,
    QJS_ABI_HASH_HI                = 3,

    /* NaN-boxing / JSValue constants */
    QJS_ABI_SIZEOF_JSVALUE         = 4,
    QJS_ABI_TAG_FIRST              = 5,
    QJS_ABI_TAG_SYMBOL             = 6,
    QJS_ABI_TAG_STRING             = 7,
    QJS_ABI_TAG_STRING_ROPE        = 8,
    QJS_ABI_TAG_OBJECT             = 9,
    QJS_ABI_TAG_INT                = 10,
    QJS_ABI_TAG_BOOL               = 11,
    QJS_ABI_TAG_NULL               = 12,
    QJS_ABI_TAG_UNDEFINED          = 13,
    QJS_ABI_TAG_UNINITIALIZED      = 14,
    QJS_ABI_TAG_CATCH_OFFSET       = 15,
    QJS_ABI_TAG_EXCEPTION          = 16,
    QJS_ABI_TAG_SHORT_BIG_INT      = 17,
    QJS_ABI_TAG_FLOAT64            = 18,
    QJS_ABI_FLOAT64_TAG_ADDEND     = 19,

    /* JSObject layout */
    QJS_ABI_OBJ_OFF_CLASS_ID       = 20,
    QJS_ABI_OBJ_OFF_SHAPE          = 21,
    QJS_ABI_OBJ_OFF_PROP           = 22,
    QJS_ABI_OBJ_FAST_ARRAY_OFF     = 23,
    QJS_ABI_OBJ_FAST_ARRAY_MASK    = 24,
    QJS_ABI_OBJ_EXTENSIBLE_OFF     = 25,
    QJS_ABI_OBJ_EXTENSIBLE_MASK    = 26,
    QJS_ABI_OBJ_IS_EXOTIC_OFF      = 27,
    QJS_ABI_OBJ_IS_EXOTIC_MASK     = 28,
    QJS_ABI_OBJ_OFF_ARRAY_SIZE     = 29,
    QJS_ABI_OBJ_OFF_ARRAY_VALUES   = 30,
    QJS_ABI_OBJ_OFF_ARRAY_PTR      = 31,
    QJS_ABI_OBJ_OFF_ARRAY_COUNT    = 32,
    QJS_ABI_OBJ_OFF_ARRAY_TA       = 33,
    QJS_ABI_OBJ_OFF_ARRAY_BUFFER   = 34,
    QJS_ABI_OBJ_OFF_FUNC_BC        = 35,
    QJS_ABI_OBJ_OFF_FUNC_VAR_REFS  = 36,
    QJS_ABI_OBJ_OFF_FUNC_HOME_OBJ  = 37,

    /* JSProperty / JSShape / JSVarRef / JSFunctionBytecode / JSContext / JSRuntime / TA / AB / RC */
    QJS_ABI_SIZEOF_JSPROPERTY      = 38,
    QJS_ABI_PROP_OFF_VALUE         = 39,
    QJS_ABI_SHAPE_OFF_PROTO        = 40,
    QJS_ABI_SHAPE_OFF_SHAPE_ID     = 41,
    QJS_ABI_VARREF_OFF_PVALUE      = 42,
    QJS_ABI_VARREF_OFF_VALUE       = 43,
    QJS_ABI_BC_OFF_BYTECODE_BUF    = 44,
    QJS_ABI_BC_OFF_BYTECODE_LEN    = 45,
    QJS_ABI_BC_OFF_CPOOL           = 46,
    QJS_ABI_BC_OFF_AOT_SLOT        = 47,
    QJS_ABI_BC_OFF_AOT_IC          = 48,
    QJS_ABI_CTX_OFF_RT             = 49,
    QJS_ABI_CTX_OFF_INT_COUNTER    = 50,
    QJS_ABI_CTX_OFF_GLOBAL_OBJ     = 51,
    QJS_ABI_CTX_STD_ARR_PROTO_OFF  = 52,
    QJS_ABI_CTX_STD_ARR_PROTO_MASK = 53,
    QJS_ABI_CTX_OFF_CLASS_PROTO    = 54,
    QJS_ABI_RT_OFF_PROTO_EPOCH     = 55,
    QJS_ABI_RT_OFF_CUR_EXCEPTION   = 56,
    QJS_ABI_TA_OFF_BUFFER          = 57,
    QJS_ABI_AB_OFF_DETACHED        = 58,
    QJS_ABI_AB_OFF_IMMUTABLE       = 59,
    QJS_ABI_SIZEOF_AOT_PROP_IC     = 60,
    QJS_ABI_REFCOUNT_NEG_OFFSET    = 61,

    /* JSClassID constants */
    QJS_ABI_CLASS_OBJECT           = 62,
    QJS_ABI_CLASS_ARRAY            = 63,
    QJS_ABI_CLASS_BYTECODE_FUNC    = 64,
    QJS_ABI_CLASS_UINT8C_ARRAY     = 65,
    QJS_ABI_CLASS_INT8_ARRAY       = 66,
    QJS_ABI_CLASS_UINT8_ARRAY      = 67,
    QJS_ABI_CLASS_INT16_ARRAY      = 68,
    QJS_ABI_CLASS_UINT16_ARRAY     = 69,
    QJS_ABI_CLASS_INT32_ARRAY      = 70,
    QJS_ABI_CLASS_UINT32_ARRAY     = 71,
    QJS_ABI_CLASS_BIGINT64_ARRAY   = 72,
    QJS_ABI_CLASS_BIGUINT64_ARRAY  = 73,
    QJS_ABI_CLASS_FLOAT16_ARRAY    = 74,
    QJS_ABI_CLASS_FLOAT32_ARRAY    = 75,
    QJS_ABI_CLASS_FLOAT64_ARRAY    = 76,

    /* Phase 1 stack-frame PC tracking for exact Error.stack line:col */
    QJS_ABI_RT_OFF_CUR_STACK_FRAME = 77,
    QJS_ABI_SF_OFF_CUR_PC          = 78,

    /* Phase 4 Tier 2 shared-memory guard fields */
    QJS_ABI_SF_IS_CTOR_OFF         = 79,
    QJS_ABI_SF_IS_CTOR_MASK        = 80,
    QJS_ABI_AB_OFF_MAX_BYTE_LEN    = 81,

    /* Direct AOT->AOT call, Global IC, and Shape Transition IC fields */
    QJS_ABI_OBJ_IS_PROTO_OFF       = 82,
    QJS_ABI_OBJ_IS_PROTO_MASK      = 83,
    QJS_ABI_CTX_OFF_GLOBAL_VAR_OBJ = 84,
    QJS_ABI_RT_OFF_STACK_LIMIT     = 85,
    QJS_ABI_RT_OFF_AOT_NEW_TARGET  = 86,
    QJS_ABI_BC_OFF_REALM           = 87,
    QJS_ABI_BC_OFF_VAR_REF_COUNT   = 88,
    QJS_ABI_BC_IS_STRICT_OFF       = 89,
    QJS_ABI_BC_IS_STRICT_MASK      = 90,
    QJS_ABI_SIZEOF_STACK_FRAME     = 91,
    QJS_ABI_SF_OFF_PREV_FRAME      = 92,
    QJS_ABI_SF_OFF_CUR_FUNC        = 93,
    QJS_ABI_SF_OFF_ARG_BUF         = 94,
    QJS_ABI_SF_OFF_ARG_COUNT       = 95,
    QJS_ABI_SF_IS_STRICT_OFF       = 96,
    QJS_ABI_SF_IS_STRICT_MASK      = 97,

    /* Speculative Tier 1.5 recompilation budget field */
    QJS_ABI_BC_OFF_AOT_SPEC_BUDGET = 98,

    /* Primitive string length, atom_type, and typeof inline fast-path fields */
    QJS_ABI_STR_OFF_LEN            = 99,
    QJS_ABI_STR_LEN_SHIFT          = 100,
    QJS_ABI_STR_LEN_MASK           = 101,
    QJS_ABI_STR_ATOM_TYPE_OFF      = 102,
    QJS_ABI_STR_ATOM_TYPE_MASK     = 103,
    QJS_ABI_STR_ATOM_TYPE_STRING   = 104,
    QJS_ABI_ROPE_OFF_LEN           = 105,
    QJS_ABI_RT_OFF_ATOM_ARRAY      = 106,
    QJS_ABI_ATOM_UNDEFINED         = 107,
    QJS_ABI_ATOM_BOOLEAN           = 108,
    QJS_ABI_ATOM_NUMBER            = 109,
    QJS_ABI_ATOM_STRING            = 110,
    QJS_ABI_ATOM_OBJECT            = 111,
    QJS_ABI_ATOM_FUNCTION          = 112,
    QJS_ABI_ATOM_SYMBOL            = 113,
    QJS_ABI_ATOM_BIGINT            = 114,

    QJS_ABI_NUM_FIELDS             = 115
};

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

    if (!out || cap == 0)
        return QJS_ABI_NUM_FIELDS;

    memset(&obj_probe, 0, sizeof(obj_probe));
    obj_probe.fast_array = 1;
    qjs_find_set_bit(&obj_probe, sizeof(obj_probe), &fast_array_off, &fast_array_mask);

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
                cb->aot_inlined = 1;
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

/* --- Phase 0 core qjs_rt_* slow-path exports --- */

/* Borrows val; bumps refcount if JS_VALUE_HAS_REF_COUNT(val). */
QJS_AOT_EXPORT void qjs_rt_dup_value(JSValueConst val)
{
    if (JS_VALUE_HAS_REF_COUNT(val)) {
        void *p = JS_VALUE_GET_PTR(val);
        JS_REF_COUNT_INC(p);
    }
}

/* Consumes val. */
QJS_AOT_EXPORT void qjs_rt_free_value(JSContext *ctx, JSValue val)
{
    JS_FreeValue(ctx, val);
}

/* Returns 0 if within stack limit, or -1 after throwing RangeError. */
QJS_AOT_EXPORT int32_t qjs_rt_check_stack(JSContext *ctx)
{
    if (js_check_stack_overflow(ctx->rt, 0)) {
        JS_ThrowStackOverflow(ctx);
        return -1;
    }
    return 0;
}

/* Resets interrupt_counter and invokes interrupt handler. Returns 0 or -1. */
QJS_AOT_EXPORT int32_t qjs_rt_poll_interrupt(JSContext *ctx)
{
    return __js_poll_interrupts(ctx) ? -1 : 0;
}

/* Consumes a and b on both ok and JS_EXCEPTION. */
QJS_AOT_EXPORT JSValue qjs_rt_add(JSContext *ctx, JSValue a, JSValue b)
{
    JSValue sp[2] = { a, b };
    if (js_add_slow(ctx, sp + 2) < 0)
        return JS_EXCEPTION;
    return sp[0];
}

/* Consumes func, this_val, and argv[0..argc-1] on both ok and JS_EXCEPTION. */
QJS_AOT_EXPORT JSValue qjs_rt_call(JSContext *ctx, JSValue func,
                                   JSValue this_val, int32_t argc,
                                   JSValue *argv)
{
    JSValue ret = JS_CallInternal(ctx, func, this_val, JS_UNDEFINED,
                                  argc, (JSValueConst *)argv, 0);
    JS_FreeValue(ctx, func);
    JS_FreeValue(ctx, this_val);
    for (int32_t i = 0; i < argc; i++)
        JS_FreeValue(ctx, argv[i]);
    return ret;
}

/* Consumes val; sets rt->current_exception and returns JS_EXCEPTION. */
QJS_AOT_EXPORT JSValue qjs_rt_throw(JSContext *ctx, JSValue val)
{
    return JS_Throw(ctx, val);
}

/*
 * Builds backtrace if needed and pops a catchable exception.
 * Returns JS_EXCEPTION (leaving exception pending) if uncatchable or none pending.
 */
QJS_AOT_EXPORT JSValue qjs_rt_catch_exception(JSContext *ctx)
{
    JSRuntime *rt = ctx->rt;
    if (JS_VALUE_GET_TAG(rt->current_exception) == JS_TAG_UNINITIALIZED)
        return JS_EXCEPTION;
    if (needs_backtrace(rt->current_exception) ||
        JS_IsUndefined(ctx->error_back_trace)) {
        build_backtrace(ctx, rt->current_exception, JS_UNDEFINED,
                        NULL, 0, 0, 0);
    }
    if (JS_IsUncatchableError(rt->current_exception))
        return JS_EXCEPTION;
    JSValue exc = rt->current_exception;
    rt->current_exception = JS_UNINITIALIZED;
    JS_FreeValueRT(rt, ctx->error_back_trace);
    ctx->error_back_trace = JS_UNDEFINED;
    return exc;
}

/* --- Phase 1 qjs_rt_* slow-path exports --- */

/* Errors */

QJS_AOT_EXPORT JSValue qjs_rt_throw_error(JSContext *ctx, uint32_t atom,
                                          int32_t code)
{
    switch (code) {
    case JS_THROW_VAR_RO:
        JS_ThrowTypeErrorReadOnly(ctx, JS_PROP_THROW, (JSAtom)atom);
        break;
    case JS_THROW_VAR_REDECL:
        JS_ThrowSyntaxErrorVarRedeclaration(ctx, (JSAtom)atom);
        break;
    case JS_THROW_VAR_UNINITIALIZED:
        JS_ThrowReferenceErrorUninitialized(ctx, (JSAtom)atom);
        break;
    case JS_THROW_ERROR_DELETE_SUPER:
        JS_ThrowReferenceError(ctx, "unsupported reference to 'super'");
        break;
    case JS_THROW_ERROR_ITERATOR_THROW:
        JS_ThrowTypeError(ctx, "iterator does not have a throw method");
        break;
    case 5:
    case 6:
        {
            JSStackFrame *sf = ctx->rt->current_stack_frame;
            JSFunctionBytecode *b = sf ? JS_GetFunctionBytecode(sf->cur_func) : NULL;
            if (b) {
                JS_ThrowReferenceErrorUninitialized2(ctx, b, (int)atom, code == 6);
            } else {
                JS_ThrowReferenceErrorUninitialized(ctx, JS_ATOM_NULL);
            }
        }
        break;
    case 7:
        JS_ThrowReferenceError(ctx, "'this' can be initialized only once");
        break;
    case 8:
        JS_ThrowTypeError(ctx, "derived class constructor must return an object or undefined");
        break;
    case 9:
        JS_ThrowTypeError(ctx, "class constructors must be invoked with 'new'");
        break;
    case 10:
        JS_ThrowTypeError(ctx, "value has no property");
        break;
    case 11:
        JS_ThrowTypeErrorNotAnObject(ctx);
        break;
    default:
        JS_ThrowInternalError(ctx, "invalid throw var type %d", code);
        break;
    }
    return JS_EXCEPTION;
}

/* Arithmetic / Bitwise / Comparison / Coercion (all JSValue inputs consumed) */

QJS_AOT_EXPORT JSValue qjs_rt_binary_arith(JSContext *ctx, int32_t op,
                                           JSValue a, JSValue b)
{
    switch (op) {
    case OP_sub:
    case OP_mul:
    case OP_div:
    case OP_mod:
    case OP_pow:
        {
            JSValue sp[2] = { a, b };
            if (js_binary_arith_slow(ctx, sp + 2, (OPCodeEnum)op) < 0)
                return JS_EXCEPTION;
            return sp[0];
        }
    default:
        JS_FreeValue(ctx, a);
        JS_FreeValue(ctx, b);
        return JS_ThrowInternalError(ctx, "invalid binary arith op %d", op);
    }
}

QJS_AOT_EXPORT JSValue qjs_rt_binary_bit(JSContext *ctx, int32_t op,
                                         JSValue a, JSValue b)
{
    JSValue sp[2] = { a, b };
    int ret;
    switch (op) {
    case OP_shr:
        ret = js_shr_slow(ctx, sp + 2);
        break;
    case OP_shl:
    case OP_sar:
    case OP_and:
    case OP_or:
    case OP_xor:
        ret = js_binary_logic_slow(ctx, sp + 2, (OPCodeEnum)op);
        break;
    default:
        JS_FreeValue(ctx, a);
        JS_FreeValue(ctx, b);
        return JS_ThrowInternalError(ctx, "invalid binary bit op %d", op);
    }
    if (ret < 0)
        return JS_EXCEPTION;
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_unary(JSContext *ctx, int32_t op, JSValue a)
{
    JSValue sp[1] = { a };
    int ret;
    switch (op) {
    case OP_not:
        ret = js_not_slow(ctx, sp + 1);
        break;
    case OP_neg:
    case OP_plus:
    case OP_inc:
    case OP_dec:
        ret = js_unary_arith_slow(ctx, sp + 1, (OPCodeEnum)op);
        break;
    default:
        JS_FreeValue(ctx, a);
        return JS_ThrowInternalError(ctx, "invalid unary op %d", op);
    }
    if (ret < 0)
        return JS_EXCEPTION;
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_post_inc(JSContext *ctx, int32_t op, JSValue a,
                                       uint32_t out_old)
{
    if (unlikely(op != OP_post_inc && op != OP_post_dec)) {
        JS_FreeValue(ctx, a);
        return JS_ThrowInternalError(ctx, "invalid post_inc op %d", op);
    }
    JSValue sp[2] = { a, JS_UNDEFINED };
    if (js_post_inc_slow(ctx, sp + 1, (OPCodeEnum)op) < 0) {
        JS_FreeValue(ctx, sp[0]);
        return JS_EXCEPTION;
    }
    *(JSValue *)(uintptr_t)out_old = sp[0];
    return sp[1];
}

QJS_AOT_EXPORT JSValue qjs_rt_cmp(JSContext *ctx, int32_t op,
                                  JSValue a, JSValue b)
{
    JSValue sp[2] = { a, b };
    int ret;
    switch (op) {
    case OP_lt:
    case OP_lte:
    case OP_gt:
    case OP_gte:
        ret = js_relational_slow(ctx, sp + 2, (OPCodeEnum)op);
        return ret < 0 ? JS_EXCEPTION : sp[0];
    case OP_eq:
        ret = js_eq_slow(ctx, sp + 2, false);
        return ret < 0 ? JS_EXCEPTION : sp[0];
    case OP_neq:
        ret = js_eq_slow(ctx, sp + 2, true);
        return ret < 0 ? JS_EXCEPTION : sp[0];
    case OP_strict_eq:
        js_strict_eq_slow(ctx, sp + 2, false);
        return sp[0];
    case OP_strict_neq:
        js_strict_eq_slow(ctx, sp + 2, true);
        return sp[0];
    case OP_in:
        ret = js_operator_in(ctx, sp + 2);
        if (ret < 0) {
            JS_FreeValue(ctx, a);
            JS_FreeValue(ctx, b);
            return JS_EXCEPTION;
        }
        return sp[0];
    case OP_private_in:
        ret = js_operator_private_in(ctx, sp + 2);
        if (ret < 0) {
            JS_FreeValue(ctx, a);
            JS_FreeValue(ctx, b);
            return JS_EXCEPTION;
        }
        return sp[0];
    case OP_instanceof:
        ret = js_operator_instanceof(ctx, sp + 2);
        if (ret < 0) {
            JS_FreeValue(ctx, a);
            JS_FreeValue(ctx, b);
            return JS_EXCEPTION;
        }
        return sp[0];
    default:
        JS_FreeValue(ctx, a);
        JS_FreeValue(ctx, b);
        return JS_ThrowInternalError(ctx, "invalid cmp op %d", op);
    }
}

/*
 * Consumes lhs and rhs. Runs JS_IsInstanceOf and populates a 4-way IC entry
 * when rhs is a standard bytecode function with resolved own data `prototype`
 * and an unoverridden non-writable/non-configurable Function.prototype[Symbol.hasInstance].
 */
QJS_AOT_EXPORT JSValue qjs_rt_instanceof_ic(JSContext *ctx,
                                            JSValue lhs, JSValue rhs,
                                            uint32_t ic)
{
    int ret = JS_IsInstanceOf(ctx, lhs, rhs);
    if (ret >= 0 && ic && JS_VALUE_GET_TAG(rhs) == JS_TAG_OBJECT) {
        JSObject *rhs_p = JS_VALUE_GET_OBJ(rhs);
        uint32_t sid = rhs_p->shape->shape_id;
        if (rhs_p->class_id == JS_CLASS_BYTECODE_FUNCTION &&
            !rhs_p->is_exotic &&
            sid != 0 && sid != QJS_AOT_IC_MEGAMORPHIC) {
            bool has_std_has_instance = false;
            JSProperty *pr = NULL;
            JSShapeProperty *prs =
                find_own_property(&pr, rhs_p, JS_ATOM_Symbol_hasInstance);
            if (!prs) {
                for (JSObject *cur = rhs_p->shape->proto; cur != NULL;
                     cur = cur->shape->proto) {
                    if (cur->is_exotic || !cur->is_prototype)
                        break;
                    prs = find_own_property(&pr, cur, JS_ATOM_Symbol_hasInstance);
                    if (prs) {
                        if ((prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE |
                                           JS_PROP_CONFIGURABLE)) == 0 &&
                            JS_VALUE_GET_TAG(pr->u.value) == JS_TAG_OBJECT) {
                            JSObject *fn_p = JS_VALUE_GET_OBJ(pr->u.value);
                            if (fn_p->class_id == JS_CLASS_C_FUNCTION &&
                                fn_p->u.cfunc.cproto == JS_CFUNC_generic &&
                                fn_p->u.cfunc.c_function.generic == js_function_hasInstance) {
                                has_std_has_instance = true;
                            }
                        }
                        break;
                    }
                }
            }
            if (has_std_has_instance) {
                JSProperty *proto_pr = NULL;
                JSShapeProperty *proto_prs =
                    find_own_property(&proto_pr, rhs_p, JS_ATOM_prototype);
                if (proto_prs && (proto_prs->flags & JS_PROP_TMASK) == 0) {
                    uint32_t epoch = ctx->rt->proto_epoch;
                    if (unlikely(epoch == 0)) {
                        ctx->rt->proto_epoch = 1;
                        epoch = 1;
                    }
                    uint32_t slot_off =
                        (uint32_t)((uintptr_t)proto_pr - (uintptr_t)rhs_p->prop);
                    QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                    if (slot->e[0].shape_id != QJS_AOT_IC_MEGAMORPHIC) {
                        bool filled = false;
                        for (int i = 0; i < QJS_AOT_IC_WAYS; i++) {
                            if (slot->e[i].shape_id == 0 ||
                                slot->e[i].shape_id == sid) {
                                slot->e[i].shape_id = sid;
                                slot->e[i].slot_offset = slot_off;
                                slot->e[i].proto_epoch = epoch;
                                slot->e[i].holder_ptr = 0;
                                filled = true;
                                break;
                            }
                        }
                        if (!filled) {
                            for (int i = 0; i < QJS_AOT_IC_WAYS; i++)
                                slot->e[i].shape_id = QJS_AOT_IC_MEGAMORPHIC;
                        }
                    }
                }
            }
        }
    }
    JS_FreeValue(ctx, lhs);
    JS_FreeValue(ctx, rhs);
    if (ret < 0)
        return JS_EXCEPTION;
    return js_bool(ret);
}

QJS_AOT_EXPORT int32_t qjs_rt_to_bool(JSContext *ctx, JSValue v)
{
    return JS_ToBoolFree(ctx, v) ? 1 : 0;
}

QJS_AOT_EXPORT JSValue qjs_rt_typeof(JSContext *ctx, JSValue v)
{
    JSAtom atom = js_operator_typeof(ctx, v);
    JS_FreeValue(ctx, v);
    return JS_AtomToString(ctx, atom);
}

QJS_AOT_EXPORT JSValue qjs_rt_typeof_is(JSContext *ctx, JSValue v,
                                        int32_t is_func)
{
    JSAtom atom = js_operator_typeof(ctx, v);
    JS_FreeValue(ctx, v);
    JSAtom target = is_func ? JS_ATOM_function : JS_ATOM_undefined;
    return js_bool(atom == target);
}

QJS_AOT_EXPORT JSValue qjs_rt_to_object(JSContext *ctx, JSValue v)
{
    if (JS_VALUE_GET_TAG(v) == JS_TAG_OBJECT)
        return v;
    JSValue ret = JS_ToObject(ctx, v);
    JS_FreeValue(ctx, v);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_to_propkey(JSContext *ctx, JSValue v)
{
    switch (JS_VALUE_GET_TAG(v)) {
    case JS_TAG_INT:
    case JS_TAG_STRING:
    case JS_TAG_SYMBOL:
        return v;
    default:
        {
            JSValue ret = JS_ToPropertyKey(ctx, v);
            JS_FreeValue(ctx, v);
            return ret;
        }
    }
}

/* Fields / Arrays / Globals / Refs */

/* Borrows obj. Populates 2-way polymorphic IC on own or prototype data hit. */
QJS_AOT_EXPORT JSValue qjs_rt_get_field_ic(JSContext *ctx, JSValueConst obj,
                                           JSAtom atom, uint32_t ic)
{
    JSValueConst orig_obj = obj;
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        JSObject *orig_p = JS_VALUE_GET_OBJ(obj);
        JSObject *p = orig_p;
        bool cacheable_chain = qjs_ic_obj_allows_atom(orig_p, atom);
        for (;;) {
            JSProperty *pr;
            JSShapeProperty *prs = find_own_property(&pr, p, atom);
            if (prs) {
                if (unlikely(prs->flags & JS_PROP_TMASK))
                    break;
                if (ic && likely(cacheable_chain)) {
                    uint32_t sid = orig_p->shape->shape_id;
                    uint32_t slot_off = (uint32_t)((uintptr_t)pr - (uintptr_t)p->prop);
                    if (p == orig_p) {
                        uint32_t val_hint = 4u;
                        int vtag = JS_VALUE_GET_TAG(pr->u.value);
                        if (vtag == JS_TAG_INT)
                            val_hint = 1u;
                        else if (JS_TAG_IS_FLOAT64(vtag))
                            val_hint = 2u;
                        qjs_aot_ic_fill((QJSAOTPropIC *)(uintptr_t)ic,
                                        sid, slot_off, val_hint, 0);
                    } else if (qjs_ic_obj_allows_atom(p, atom)) {
                        uint32_t epoch = ctx->rt->proto_epoch;
                        if (unlikely(epoch == 0)) {
                            ctx->rt->proto_epoch = 1;
                            epoch = 1;
                        }
                        qjs_aot_ic_fill((QJSAOTPropIC *)(uintptr_t)ic,
                                        sid, slot_off, epoch,
                                        (uint32_t)(uintptr_t)p);
                    }
                }
                return js_dup(pr->u.value);
            }
            if (unlikely(!qjs_ic_obj_allows_atom(p, atom))) {
                obj = JS_MKPTR(JS_TAG_OBJECT, p);
                break;
            }
            p = p->shape->proto;
            if (!p)
                return JS_UNDEFINED;
        }
    }
    return JS_GetPropertyInternal(ctx, obj, atom, orig_obj, false);
}

static inline bool qjs_proto_chain_allows_create(JSObject *proto, JSAtom atom)
{
    for (JSObject *cur = proto; cur != NULL; cur = cur->shape->proto) {
        if (unlikely(cur->is_exotic))
            return false;
        JSProperty *pr;
        JSShapeProperty *prs = find_own_property(&pr, cur, atom);
        if (prs) {
            return (prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE)) == JS_PROP_WRITABLE;
        }
    }
    return true;
}

/* Consumes obj and val. Populates 4-way polymorphic IC on own writable data hit. */
QJS_AOT_EXPORT int32_t qjs_rt_put_field_ic(JSContext *ctx, JSValue obj,
                                           JSAtom atom, JSValue val,
                                           uint32_t ic)
{
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        if (likely(qjs_ic_obj_allows_atom(p, atom))) {
            JSProperty *pr;
            JSShapeProperty *prs = find_own_property(&pr, p, atom);
            if (prs && likely((prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE |
                                             JS_PROP_LENGTH)) == JS_PROP_WRITABLE)) {
                if (ic) {
                    uint32_t sid = p->shape->shape_id;
                    uint32_t slot_off = (uint32_t)((uintptr_t)pr - (uintptr_t)p->prop);
                    qjs_aot_ic_fill((QJSAOTPropIC *)(uintptr_t)ic,
                                    sid, slot_off, 0, 0);
                }
                set_value(ctx, &pr->u.value, val);
                JS_FreeValue(ctx, obj);
                return 0;
            }
            /* Fast hashed shape-transition path for creating new own data properties
             * (e.g. inside constructors) without entering JS_SetPropertyInternal2. */
            if (!prs && likely(p->extensible && !p->is_exotic && !p->is_prototype &&
                               p->shape->is_hashed && p->shape->deleted_prop_count == 0 &&
                               !__JS_AtomIsTaggedInt(atom)) &&
                likely(qjs_proto_chain_allows_create(p->shape->proto, atom))) {
                JSShape *old_sh = p->shape;
                JSShape *new_sh = find_hashed_shape_prop(ctx->rt, old_sh, atom, JS_PROP_C_W_E);
                if (likely(new_sh != NULL && new_sh->deleted_prop_count == 0)) {
                    if (new_sh->prop_size > old_sh->prop_size) {
                        JSProperty *new_prop = js_realloc_obj_prop(
                            ctx, p, old_sh->prop_count, new_sh->prop_size);
                        if (unlikely(!new_prop)) {
                            JS_FreeValue(ctx, val);
                            JS_FreeValue(ctx, obj);
                            return -1;
                        }
                        p->prop = new_prop;
                    }
                    js_dup_shape(new_sh);
                    js_free_shape(ctx->rt, old_sh);
                    p->shape = new_sh;
                    p->prop[new_sh->prop_count - 1].u.value = val;
                    JS_FreeValue(ctx, obj);
                    return 0;
                }
            }
        }
    }
    int ret = JS_SetPropertyInternal2(ctx, obj, atom, val, obj,
                                      JS_PROP_THROW_STRICT);
    JS_FreeValue(ctx, obj);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes key. */
QJS_AOT_EXPORT JSValue qjs_rt_get_array_el(JSContext *ctx, JSValueConst obj,
                                           JSValue key)
{
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT &&
               JS_VALUE_GET_TAG(key) == JS_TAG_INT)) {
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        uint32_t idx = (uint32_t)JS_VALUE_GET_INT(key);
        JSValue val;
        if (likely(p->class_id == JS_CLASS_ARRAY && idx < p->u.array.count))
            return js_dup(p->u.array.u.values[idx]);
        if (js_get_fast_array_element(ctx, p, idx, &val))
            return val;
    }
    return JS_GetPropertyValue(ctx, obj, key);
}

/* Consumes obj, key, val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_array_el(JSContext *ctx, JSValue obj,
                                           JSValue key, JSValue val)
{
    if (likely(JS_VALUE_GET_TAG(key) == JS_TAG_INT &&
               JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        uint32_t idx = (uint32_t)JS_VALUE_GET_INT(key);
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        if (likely(p->class_id == JS_CLASS_ARRAY && idx < p->u.array.count)) {
            set_value(ctx, &p->u.array.u.values[idx], val);
            JS_FreeValue(ctx, obj);
            return 0;
        }
    }
    int ret = JS_SetPropertyValue(ctx, obj, key, val, JS_PROP_THROW_STRICT);
    JS_FreeValue(ctx, obj);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_field(JSContext *ctx, JSValueConst obj,
                                           JSAtom atom, JSValue val)
{
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        JSShape *old_sh = p->shape;
        if (likely(p->extensible && !p->is_exotic && !p->is_prototype &&
                   old_sh->is_hashed && old_sh->deleted_prop_count == 0 &&
                   !__JS_AtomIsTaggedInt(atom))) {
            JSProperty *pr;
            if (likely(old_sh->prop_count == 0 || !find_own_property(&pr, p, atom))) {
                JSShape *new_sh = find_hashed_shape_prop(ctx->rt, old_sh, atom, JS_PROP_C_W_E);
                if (likely(new_sh != NULL && new_sh->deleted_prop_count == 0)) {
                    if (unlikely(new_sh->prop_size > old_sh->prop_size)) {
                        JSProperty *new_prop = js_realloc_obj_prop(
                            ctx, p, old_sh->prop_count, new_sh->prop_size);
                        if (unlikely(!new_prop)) {
                            JS_FreeValue(ctx, val);
                            return -1;
                        }
                        p->prop = new_prop;
                    }
                    js_dup_shape(new_sh);
                    js_free_shape(ctx->rt, old_sh);
                    p->shape = new_sh;
                    p->prop[new_sh->prop_count - 1].u.value = val;
                    return 0;
                }
            }
        }
    }
    int ret = JS_DefinePropertyValue(ctx, obj, atom, val,
                                     JS_PROP_C_W_E | JS_PROP_THROW);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj and key, consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_array_el(JSContext *ctx, JSValueConst obj,
                                              JSValueConst key, JSValue val)
{
    int ret = JS_DefinePropertyValueValue(ctx, obj, js_dup(key), val,
                                          JS_PROP_C_W_E | JS_PROP_THROW);
    return ret < 0 ? -1 : 0;
}

/* Consumes obj and prop. */
QJS_AOT_EXPORT JSValue qjs_rt_delete(JSContext *ctx, JSValue obj, JSValue prop)
{
    JSValue sp[2] = { obj, prop };
    if (js_operator_delete(ctx, sp + 2) < 0) {
        JS_FreeValue(ctx, obj);
        JS_FreeValue(ctx, prop);
        return JS_EXCEPTION;
    }
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_delete_var(JSContext *ctx, JSAtom atom)
{
    int ret = JS_DeleteGlobalVar(ctx, atom);
    if (unlikely(ret < 0))
        return JS_EXCEPTION;
    return js_bool(ret);
}

QJS_AOT_EXPORT JSValue qjs_rt_get_var(JSContext *ctx, JSAtom atom,
                                      int32_t undef_ok)
{
    return JS_GetGlobalVar(ctx, atom, undef_ok ? false : true);
}

QJS_AOT_EXPORT JSValue qjs_rt_get_var_ic(JSContext *ctx, JSAtom atom,
                                         int32_t undef_ok, uint32_t ic)
{
    JSObject *gv = JS_VALUE_GET_OBJ(ctx->global_var_obj);
    JSProperty *pr;
    JSShapeProperty *prs = find_own_property(&pr, gv, atom);
    if (prs) {
        if (unlikely(JS_IsUninitialized(pr->u.value)))
            return JS_ThrowReferenceErrorUninitialized(ctx, prs->atom);
        if (ic && likely((prs->flags & JS_PROP_TMASK) == 0)) {
            uint32_t gv_sid = gv->shape->shape_id;
            if (gv_sid != 0 && gv_sid != QJS_AOT_IC_MEGAMORPHIC) {
                QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                slot->e[0].shape_id = gv_sid;
                slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)gv->prop);
                slot->e[0].proto_epoch = 0;
                slot->e[0].holder_ptr = 1;
            }
        }
        return js_dup(pr->u.value);
    }

    JSObject *g = JS_VALUE_GET_OBJ(ctx->global_obj);
    prs = find_own_property(&pr, g, atom);
    if (prs && likely((prs->flags & JS_PROP_TMASK) == 0)) {
        if (ic && likely(!g->is_exotic)) {
            uint32_t gv_sid = gv->shape->shape_id;
            uint32_t g_sid = g->shape->shape_id;
            if (gv_sid != 0 && g_sid != 0 &&
                gv_sid != QJS_AOT_IC_MEGAMORPHIC &&
                g_sid != QJS_AOT_IC_MEGAMORPHIC) {
                QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                slot->e[0].shape_id = gv_sid;
                slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)g->prop);
                slot->e[0].proto_epoch = g_sid;
                slot->e[0].holder_ptr = 0;
            }
        }
        return js_dup(pr->u.value);
    }
    return JS_GetPropertyInternal(ctx, ctx->global_obj, atom,
                                  ctx->global_obj, undef_ok ? false : true);
}

/* Consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_var(JSContext *ctx, JSAtom atom, JSValue val,
                                      int32_t is_init)
{
    int ret = JS_SetGlobalVar(ctx, atom, val, is_init ? 1 : 0);
    return ret < 0 ? -1 : 0;
}

/* Consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_var_ic(JSContext *ctx, JSAtom atom,
                                         JSValue val, int32_t is_init,
                                         uint32_t ic)
{
    if (likely(!is_init)) {
        JSObject *gv = JS_VALUE_GET_OBJ(ctx->global_var_obj);
        JSProperty *pr;
        JSShapeProperty *prs = find_own_property(&pr, gv, atom);
        if (prs) {
            if (unlikely(JS_IsUninitialized(pr->u.value))) {
                JS_FreeValue(ctx, val);
                JS_ThrowReferenceErrorUninitialized(ctx, prs->atom);
                return -1;
            }
            if (unlikely(!(prs->flags & JS_PROP_WRITABLE))) {
                JS_FreeValue(ctx, val);
                return JS_ThrowTypeErrorReadOnly(ctx, JS_PROP_THROW, atom) < 0 ? -1 : 0;
            }
            if (ic && likely((prs->flags & (JS_PROP_TMASK | JS_PROP_LENGTH)) == 0)) {
                uint32_t gv_sid = gv->shape->shape_id;
                if (gv_sid != 0 && gv_sid != QJS_AOT_IC_MEGAMORPHIC) {
                    QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                    slot->e[0].shape_id = gv_sid;
                    slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)gv->prop);
                    slot->e[0].proto_epoch = 0;
                    slot->e[0].holder_ptr = 1;
                }
            }
            set_value(ctx, &pr->u.value, val);
            return 0;
        }
        JSObject *g = JS_VALUE_GET_OBJ(ctx->global_obj);
        prs = find_own_property(&pr, g, atom);
        if (prs && likely((prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE |
                                         JS_PROP_LENGTH)) == JS_PROP_WRITABLE)) {
            if (ic && likely(!g->is_exotic)) {
                uint32_t gv_sid = gv->shape->shape_id;
                uint32_t g_sid = g->shape->shape_id;
                if (gv_sid != 0 && g_sid != 0 &&
                    gv_sid != QJS_AOT_IC_MEGAMORPHIC &&
                    g_sid != QJS_AOT_IC_MEGAMORPHIC) {
                    QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                    slot->e[0].shape_id = gv_sid;
                    slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)g->prop);
                    slot->e[0].proto_epoch = g_sid;
                    slot->e[0].holder_ptr = 0;
                }
            }
            set_value(ctx, &pr->u.value, val);
            return 0;
        }
    }
    int ret = JS_SetGlobalVar(ctx, atom, val, is_init ? 1 : 0);
    return ret < 0 ? -1 : 0;
}

QJS_AOT_EXPORT int32_t qjs_rt_define_var(JSContext *ctx, JSAtom atom,
                                         int32_t flags, int32_t check_only)
{
    int ret = check_only ? JS_CheckDefineGlobalVar(ctx, atom, flags)
                         : JS_DefineGlobalVar(ctx, atom, flags);
    return ret < 0 ? -1 : 0;
}

/* Consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_func(JSContext *ctx, JSAtom atom,
                                          JSValue val, int32_t flags)
{
    int ret = JS_DefineGlobalFunction(ctx, atom, val, flags);
    JS_FreeValue(ctx, val);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj and prop. */
QJS_AOT_EXPORT JSValue qjs_rt_get_ref_value(JSContext *ctx, JSValueConst obj,
                                            JSValueConst prop)
{
    if (unlikely(JS_IsUndefined(obj))) {
        JSAtom atom = JS_ValueToAtom(ctx, prop);
        if (atom != JS_ATOM_NULL) {
            JS_ThrowReferenceErrorNotDefined(ctx, atom);
            JS_FreeAtom(ctx, atom);
        }
        return JS_EXCEPTION;
    }
    return JS_GetPropertyValue(ctx, obj, js_dup(prop));
}

/* Consumes obj, prop, val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_ref_value(JSContext *ctx, JSValue obj,
                                            JSValue prop, JSValue val)
{
    int flags = JS_PROP_THROW_STRICT;
    if (unlikely(JS_IsUndefined(obj))) {
        if (is_strict_mode(ctx)) {
            JSAtom atom = JS_ValueToAtom(ctx, prop);
            if (atom != JS_ATOM_NULL) {
                JS_ThrowReferenceErrorNotDefined(ctx, atom);
                JS_FreeAtom(ctx, atom);
            }
            JS_FreeValue(ctx, prop);
            JS_FreeValue(ctx, val);
            return -1;
        }
        obj = js_dup(ctx->global_obj);
    } else if (is_strict_mode(ctx)) {
        flags |= JS_PROP_NO_ADD;
    }
    int ret = JS_SetPropertyValue(ctx, obj, prop, val, flags);
    JS_FreeValue(ctx, obj);
    return ret < 0 ? -1 : 0;
}

QJS_AOT_EXPORT JSValue qjs_rt_make_var_ref(JSContext *ctx, JSAtom atom,
                                           uint32_t out_prop)
{
    JSValue sp[2] = { JS_UNDEFINED, JS_UNDEFINED };
    if (JS_GetGlobalVarRef(ctx, atom, sp) < 0)
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_prop = sp[1];
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_make_local_ref(JSContext *ctx, int32_t kind,
                                             JSAtom atom, int32_t idx,
                                             uint32_t out_prop)
{
    JSRuntime *rt = ctx->rt;
    JSStackFrame *sf = rt->current_stack_frame;
    if (unlikely(!sf))
        return JS_ThrowInternalError(ctx, "missing stack frame for local ref");
    JSObject *fn_obj = JS_VALUE_GET_OBJ(sf->cur_func);
    JSVarRef *var_ref;

    JSValue obj = JS_NewObjectProto(ctx, JS_NULL);
    if (unlikely(JS_IsException(obj)))
        return JS_EXCEPTION;

    if (kind == 2) {
        var_ref = fn_obj->u.func.var_refs[idx];
        JS_REF_COUNT_INC(var_ref);
    } else {
        var_ref = get_var_ref(ctx, sf, idx, kind == 1);
        if (unlikely(!var_ref)) {
            JS_FreeValue(ctx, obj);
            return JS_EXCEPTION;
        }
    }

    JSProperty *pr = add_property(ctx, JS_VALUE_GET_OBJ(obj), atom,
                                  JS_PROP_WRITABLE | JS_PROP_VARREF);
    if (unlikely(!pr)) {
        free_var_ref(rt, var_ref);
        JS_FreeValue(ctx, obj);
        return JS_EXCEPTION;
    }
    pr->u.var_ref = var_ref;

    JSValue prop = JS_AtomToValue(ctx, atom);
    if (unlikely(JS_IsException(prop))) {
        JS_FreeValue(ctx, obj);
        return JS_EXCEPTION;
    }
    *(JSValue *)(uintptr_t)out_prop = prop;
    return obj;
}

/* Objects / Classes / Literals */

static inline JSValue qjs_new_plain_object_from_shape(JSContext *ctx, JSShape *sh);

QJS_AOT_EXPORT JSValue qjs_rt_new_object(JSContext *ctx)
{
    JSObject *proto = object_or_null(ctx->class_proto[JS_CLASS_OBJECT]);
    JSShape *sh = find_hashed_shape_proto(ctx->rt, proto);
    if (likely(sh != NULL)) {
        js_dup_shape(sh);
        return qjs_new_plain_object_from_shape(ctx, sh);
    }
    return JS_NewObject(ctx);
}

QJS_AOT_EXPORT JSValue qjs_rt_new_array(JSContext *ctx)
{
    return JS_NewArray(ctx);
}

/* Consumes argv[0..argc-1] on both ok and error. */
QJS_AOT_EXPORT JSValue qjs_rt_array_from(JSContext *ctx, int32_t argc,
                                         const JSValue *argv)
{
    return JS_NewArrayFrom(ctx, argc, argv);
}

QJS_AOT_EXPORT JSValue qjs_rt_atom_to_value(JSContext *ctx, JSAtom atom)
{
    return JS_AtomToValue(ctx, atom);
}

QJS_AOT_EXPORT JSValue qjs_rt_private_symbol(JSContext *ctx, JSAtom atom)
{
    return JS_NewSymbolFromAtom(ctx, atom, JS_ATOM_TYPE_PRIVATE);
}

/* Borrows this_val. */
QJS_AOT_EXPORT JSValue qjs_rt_push_this(JSContext *ctx, JSValueConst this_val)
{
    if (!is_strict_mode(ctx)) {
        uint32_t tag = JS_VALUE_GET_TAG(this_val);
        if (likely(tag == JS_TAG_OBJECT))
            return js_dup(this_val);
        if (tag == JS_TAG_NULL || tag == JS_TAG_UNDEFINED)
            return js_dup(ctx->global_obj);
        return JS_ToObject(ctx, this_val);
    }
    return js_dup(this_val);
}

/* Borrows argv. */
QJS_AOT_EXPORT JSValue qjs_rt_special_object(JSContext *ctx, int32_t kind,
                                             int32_t argc,
                                             JSValueConst *argv)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    JSObject *p = sf ? JS_VALUE_GET_OBJ(sf->cur_func) : NULL;
    JSFunctionBytecode *b = p ? p->u.func.function_bytecode : NULL;

    switch (kind) {
    case OP_SPECIAL_OBJECT_ARGUMENTS:
        return js_build_arguments(ctx, argc, argv);
    case OP_SPECIAL_OBJECT_MAPPED_ARGUMENTS:
        if (unlikely(!sf || !b))
            return JS_ThrowInternalError(ctx, "missing frame for mapped arguments");
        return js_build_mapped_arguments(ctx, argc, argv, sf,
                                         min_int(argc, b->arg_count));
    case OP_SPECIAL_OBJECT_THIS_FUNC:
        return sf ? js_dup(sf->cur_func) : JS_UNDEFINED;
    case OP_SPECIAL_OBJECT_NEW_TARGET:
        return js_dup(ctx->rt->aot_cur_new_target);
    case OP_SPECIAL_OBJECT_HOME_OBJECT:
        {
            JSObject *p1 = p ? p->u.func.home_object : NULL;
            if (unlikely(!p1))
                return JS_UNDEFINED;
            return js_dup(JS_MKPTR(JS_TAG_OBJECT, p1));
        }
    case OP_SPECIAL_OBJECT_VAR_OBJECT:
        return JS_NewObjectProto(ctx, JS_NULL);
    case OP_SPECIAL_OBJECT_IMPORT_META:
        return js_import_meta(ctx);
    case OP_SPECIAL_OBJECT_NULL_PROTO:
        return JS_NewObjectProtoClass(ctx, JS_NULL, JS_CLASS_OBJECT);
    default:
        return JS_ThrowInternalError(ctx, "invalid special_object kind %d", kind);
    }
}

/* Borrows argv. */
QJS_AOT_EXPORT JSValue qjs_rt_rest(JSContext *ctx, int32_t first,
                                   int32_t argc, JSValueConst *argv)
{
    int i = min_int(first, argc);
    int n = argc - i;
    return js_create_array(ctx, n, n > 0 ? &argv[i] : NULL);
}

/* Consumes pat and bc. */
QJS_AOT_EXPORT JSValue qjs_rt_regexp(JSContext *ctx, JSValue pat, JSValue bc)
{
    return js_regexp_constructor_internal(ctx, JS_UNDEFINED, pat, bc);
}

/* Borrows obj. */
QJS_AOT_EXPORT int32_t qjs_rt_set_name(JSContext *ctx, JSValueConst obj,
                                       JSAtom atom)
{
    int ret = JS_DefineObjectName(ctx, obj, atom, JS_PROP_CONFIGURABLE);
    return ret < 0 ? -1 : 0;
}

/* Borrows key and obj. */
QJS_AOT_EXPORT int32_t qjs_rt_set_name_computed(JSContext *ctx,
                                                JSValueConst key,
                                                JSValueConst obj)
{
    int ret = JS_DefineObjectNameComputed(ctx, obj, key, JS_PROP_CONFIGURABLE);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes proto. */
QJS_AOT_EXPORT int32_t qjs_rt_set_proto(JSContext *ctx, JSValueConst obj,
                                        JSValue proto)
{
    int ret = 0;
    if (JS_IsObject(proto) || JS_IsNull(proto))
        ret = JS_SetPrototypeInternal(ctx, obj, proto, true);
    JS_FreeValue(ctx, proto);
    return ret < 0 ? -1 : 0;
}

/* Borrows home and fn. */
QJS_AOT_EXPORT void qjs_rt_set_home_object(JSContext *ctx, JSValueConst home,
                                           JSValueConst fn)
{
    js_method_set_home_object(ctx, unsafe_unconst(fn), unsafe_unconst(home));
}

static int32_t qjs_rt_define_method_impl(JSContext *ctx, JSValueConst obj,
                                         JSAtom atom, JSValue fn,
                                         int32_t op_flags)
{
    int flags = JS_PROP_HAS_CONFIGURABLE | JS_PROP_CONFIGURABLE |
                JS_PROP_HAS_ENUMERABLE | JS_PROP_THROW;
    if (op_flags & OP_DEFINE_METHOD_ENUMERABLE)
        flags |= JS_PROP_ENUMERABLE;
    op_flags &= 3;

    JSValue value = JS_UNDEFINED;
    JSValue getter = JS_UNDEFINED;
    JSValue setter = JS_UNDEFINED;
    if (op_flags == OP_DEFINE_METHOD_METHOD) {
        value = fn;
        flags |= JS_PROP_HAS_VALUE | JS_PROP_HAS_WRITABLE | JS_PROP_WRITABLE;
    } else if (op_flags == OP_DEFINE_METHOD_GETTER) {
        getter = fn;
        flags |= JS_PROP_HAS_GET;
    } else {
        setter = fn;
        flags |= JS_PROP_HAS_SET;
    }

    int ret = js_method_set_properties(ctx, fn, atom, flags, unsafe_unconst(obj));
    if (ret >= 0) {
        ret = JS_DefineProperty(ctx, obj, atom, value, getter, setter, flags);
    }
    JS_FreeValue(ctx, fn);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes fn. */
QJS_AOT_EXPORT int32_t qjs_rt_define_method(JSContext *ctx, JSValueConst obj,
                                            JSAtom atom, JSValue fn,
                                            int32_t op_flags)
{
    return qjs_rt_define_method_impl(ctx, obj, atom, fn, op_flags);
}

/* Borrows obj, consumes key and fn. */
QJS_AOT_EXPORT int32_t qjs_rt_define_method_computed(JSContext *ctx,
                                                     JSValueConst obj,
                                                     JSValue key, JSValue fn,
                                                     int32_t op_flags)
{
    JSAtom atom = JS_ValueToAtom(ctx, key);
    JS_FreeValue(ctx, key);
    if (unlikely(atom == JS_ATOM_NULL)) {
        JS_FreeValue(ctx, fn);
        return -1;
    }
    int32_t ret = qjs_rt_define_method_impl(ctx, obj, atom, fn, op_flags);
    JS_FreeAtom(ctx, atom);
    return ret;
}

/* sp_buf = [arr, pos, enumobj]; updates sp_buf[1], consumes sp_buf[2] on ok & err. */
QJS_AOT_EXPORT int32_t qjs_rt_append(JSContext *ctx, JSValue *sp_buf)
{
    int ret = js_append_enumerate(ctx, sp_buf + 3);
    JS_FreeValue(ctx, sp_buf[2]);
    sp_buf[2] = JS_UNDEFINED;
    return ret < 0 ? -1 : 0;
}

/* Borrows target, src, excl. */
QJS_AOT_EXPORT int32_t qjs_rt_copy_data_properties(JSContext *ctx,
                                                   JSValueConst target,
                                                   JSValueConst src,
                                                   JSValueConst excl)
{
    int ret = JS_CopyDataProperties(ctx, unsafe_unconst(target),
                                    unsafe_unconst(src),
                                    unsafe_unconst(excl), false);
    return ret < 0 ? -1 : 0;
}

/*
 * sp_buf = [name?, parent, bfunc]; runs js_op_define_class at
 * sp_buf + (is_computed ? 3 : 2), leaving [name?, ctor, proto].
 * On error parent & bfunc are freed, name is untouched.
 */
QJS_AOT_EXPORT int32_t qjs_rt_define_class(JSContext *ctx, JSValue *sp_buf,
                                           JSAtom atom, int32_t flags,
                                           int32_t is_computed)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    JSObject *p = sf ? JS_VALUE_GET_OBJ(sf->cur_func) : NULL;
    JSVarRef **cur_var_refs = p ? p->u.func.var_refs : NULL;
    JSValue *sp = sp_buf + (is_computed ? 3 : 2);
    int ret = js_op_define_class(ctx, sp, atom, flags, cur_var_refs, sf,
                                 is_computed != 0);
    return ret < 0 ? -1 : 0;
}

/* Consumes val. */
QJS_AOT_EXPORT JSValue qjs_rt_get_super(JSContext *ctx, JSValue val)
{
    JSValue proto = JS_GetPrototype(ctx, val);
    JS_FreeValue(ctx, val);
    return proto;
}

/* Consumes this_v, obj, key. */
QJS_AOT_EXPORT JSValue qjs_rt_get_super_value(JSContext *ctx, JSValue this_v,
                                              JSValue obj, JSValue key)
{
    JSAtom atom = JS_ValueToAtom(ctx, key);
    JSValue val = JS_EXCEPTION;
    if (likely(atom != JS_ATOM_NULL)) {
        val = JS_GetPropertyInternal(ctx, obj, atom, this_v, false);
        JS_FreeAtom(ctx, atom);
    }
    JS_FreeValue(ctx, key);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, this_v);
    return val;
}

/* Consumes this_v, obj, key, val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_super_value(JSContext *ctx, JSValue this_v,
                                              JSValue obj, JSValue key,
                                              JSValue val)
{
    if (JS_VALUE_GET_TAG(obj) != JS_TAG_OBJECT) {
        JS_ThrowTypeErrorNotAnObject(ctx);
        JS_FreeValue(ctx, this_v);
        JS_FreeValue(ctx, obj);
        JS_FreeValue(ctx, key);
        JS_FreeValue(ctx, val);
        return -1;
    }
    JSAtom atom = JS_ValueToAtom(ctx, key);
    if (unlikely(atom == JS_ATOM_NULL)) {
        JS_FreeValue(ctx, this_v);
        JS_FreeValue(ctx, obj);
        JS_FreeValue(ctx, key);
        JS_FreeValue(ctx, val);
        return -1;
    }
    int ret = JS_SetPropertyInternal2(ctx, obj, atom, val, this_v,
                                      JS_PROP_THROW_STRICT);
    JS_FreeAtom(ctx, atom);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, key);
    return ret < 0 ? -1 : 0;
}

/* Consumes obj and sym. */
QJS_AOT_EXPORT JSValue qjs_rt_get_private_field(JSContext *ctx, JSValue obj,
                                                JSValue sym)
{
    JSValue val = JS_GetPrivateField(ctx, obj, sym);
    JS_FreeValue(ctx, sym);
    JS_FreeValue(ctx, obj);
    return val;
}

/* Consumes obj, val, sym (note arg order: obj, val, sym). */
QJS_AOT_EXPORT int32_t qjs_rt_put_private_field(JSContext *ctx, JSValue obj,
                                                JSValue val, JSValue sym)
{
    int ret = JS_SetPrivateField(ctx, obj, sym, val);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, sym);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes sym and val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_private_field(JSContext *ctx,
                                                   JSValueConst obj,
                                                   JSValue sym, JSValue val)
{
    int ret = JS_DefinePrivateField(ctx, obj, sym, val);
    JS_FreeValue(ctx, sym);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj and brand; returns 0 ok or -1 throwing TypeError. */
QJS_AOT_EXPORT int32_t qjs_rt_check_brand(JSContext *ctx, JSValueConst obj,
                                          JSValueConst brand)
{
    int ret = JS_CheckBrand(ctx, obj, brand);
    if (ret < 0)
        return -1;
    if (!ret) {
        JS_ThrowTypeError(ctx, "invalid brand on object");
        return -1;
    }
    return 0;
}

/* Consumes obj and brand. */
QJS_AOT_EXPORT int32_t qjs_rt_add_brand(JSContext *ctx, JSValue obj,
                                        JSValue brand)
{
    int ret = JS_AddBrand(ctx, obj, brand);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, brand);
    return ret < 0 ? -1 : 0;
}

/* Borrows func_obj and argv; uses rt->aot_cur_new_target. */
QJS_AOT_EXPORT JSValue qjs_rt_init_ctor(JSContext *ctx, JSValueConst func_obj,
                                        int32_t argc, JSValueConst *argv)
{
    JSValue nt = ctx->rt->aot_cur_new_target;
    if (JS_IsUndefined(nt)) {
        JS_ThrowTypeError(ctx, "class constructors must be invoked with 'new'");
        return JS_EXCEPTION;
    }
    JSValue super = JS_GetPrototype(ctx, func_obj);
    if (JS_IsException(super))
        return JS_EXCEPTION;
    JSValue ret = JS_CallConstructor2(ctx, super, nt, argc, argv);
    JS_FreeValue(ctx, super);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_get_new_target(JSContext *ctx)
{
    return js_dup(ctx->rt->aot_cur_new_target);
}

/* Closures / VarRefs */

QJS_AOT_EXPORT JSValue qjs_rt_fclosure(JSContext *ctx, uint32_t cpool_idx)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    if (unlikely(!sf))
        return JS_ThrowInternalError(ctx, "missing stack frame for fclosure");
    JSObject *p = JS_VALUE_GET_OBJ(sf->cur_func);
    JSFunctionBytecode *b = p->u.func.function_bytecode;
    if (unlikely(!b || cpool_idx >= (uint32_t)b->cpool_count))
        return JS_ThrowInternalError(ctx, "fclosure cpool index out of bounds");
    JSValue bfunc = js_dup(b->cpool[cpool_idx]);
    return js_closure(ctx, bfunc, p->u.func.var_refs, sf);
}

/* Consumes init_val; stores detached JSVarRef in sf->var_refs[var_ref_idx]. */
QJS_AOT_EXPORT uint32_t qjs_rt_new_var_ref(JSContext *ctx, uint32_t var_ref_idx,
                                           JSValue init_val)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    if (unlikely(!sf || !sf->var_refs || var_ref_idx >= sf->var_ref_count)) {
        JS_FreeValue(ctx, init_val);
        JS_ThrowInternalError(ctx, "invalid var_ref_idx %u", var_ref_idx);
        return 0;
    }
    JSVarRef *vr = js_create_var_ref(ctx, true);
    if (unlikely(!vr)) {
        JS_FreeValue(ctx, init_val);
        return 0;
    }
    vr->value = init_val;
    if (unlikely(sf->var_refs[var_ref_idx] != NULL))
        free_var_ref(ctx->rt, sf->var_refs[var_ref_idx]);
    sf->var_refs[var_ref_idx] = vr;
    return (uint32_t)(uintptr_t)vr;
}

/* Clones old->value into fresh detached JSVarRef and releases old from frame. */
QJS_AOT_EXPORT uint32_t qjs_rt_close_loc(JSContext *ctx, uint32_t var_ref_idx)
{
    JSRuntime *rt = ctx->rt;
    JSStackFrame *sf = rt->current_stack_frame;
    if (unlikely(!sf || !sf->var_refs || var_ref_idx >= sf->var_ref_count)) {
        JS_ThrowInternalError(ctx, "invalid var_ref_idx %u", var_ref_idx);
        return 0;
    }
    JSVarRef *old = sf->var_refs[var_ref_idx];
    JSVarRef *vr = js_create_var_ref(ctx, true);
    if (unlikely(!vr))
        return 0;
    if (old) {
        vr->value = js_dup(old->value);
        free_var_ref(rt, old);
    }
    sf->var_refs[var_ref_idx] = vr;
    return (uint32_t)(uintptr_t)vr;
}

/* Cold exception helper for direct AOT->AOT call_indirect frames. */
QJS_AOT_EXPORT void qjs_rt_on_call_exception(JSContext *ctx)
{
    JSRuntime *rt = ctx->rt;
    if (needs_backtrace(rt->current_exception) ||
        JS_IsUndefined(ctx->error_back_trace)) {
        build_backtrace(ctx, rt->current_exception, JS_UNDEFINED,
                        NULL, 0, 0, 0);
    }
}

/* Calls (all JSValue inputs and argv elements consumed) */

QJS_AOT_EXPORT JSValue qjs_rt_call0(JSContext *ctx, JSValue fn, JSValue this_v)
{
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 0, NULL, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_call1(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue a0)
{
    JSValue argv[1] = { a0 };
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 1,
                                  (JSValueConst *)argv, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, argv[0]);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_call2(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue a0, JSValue a1)
{
    JSValue argv[2] = { a0, a1 };
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 2,
                                  (JSValueConst *)argv, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, argv[0]);
    JS_FreeValue(ctx, argv[1]);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_call3(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue a0, JSValue a1, JSValue a2)
{
    JSValue argv[3] = { a0, a1, a2 };
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 3,
                                  (JSValueConst *)argv, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, argv[0]);
    JS_FreeValue(ctx, argv[1]);
    JS_FreeValue(ctx, argv[2]);
    return ret;
}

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
 * Every cached entry marks its bytecode(s) aot_inlined = 1 so freeing any
 * cached constructor/init function or mutating/freeing any prototype bumps
 * rt->proto_epoch. No JSShape* or refcounted JSValue is ever retained.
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
        if (unlikely(ifp->shape->shape_id != e->init_shape_id))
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
        target_b->aot_inlined = 1;
    }

    e->init_bc = (uintptr_t)target_b;
    b->aot_inlined = 1;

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

QJS_AOT_EXPORT JSValue qjs_rt_apply(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue args_obj, int32_t magic)
{
    JSValueConst args[2] = { this_v, args_obj };
    JSValue ret = js_function_apply(ctx, fn, 2, args, magic);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, args_obj);
    return ret;
}

/* Iterators */

/* Consumes obj. */
QJS_AOT_EXPORT JSValue qjs_rt_for_in_start(JSContext *ctx, JSValue obj)
{
    return build_for_in_iterator(ctx, obj);
}

/* Borrows iter; writes JS_TRUE/JS_FALSE to *out_done. */
QJS_AOT_EXPORT JSValue qjs_rt_for_in_next(JSContext *ctx, JSValueConst iter,
                                          uint32_t out_done)
{
    JSValue sp[3] = { unsafe_unconst(iter), JS_UNDEFINED, JS_UNDEFINED };
    if (js_for_in_next(ctx, sp + 1) < 0)
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_done = sp[2];
    return sp[1];
}

/* Consumes iterable; writes owned next method to *out_next. */
QJS_AOT_EXPORT JSValue qjs_rt_for_of_start(JSContext *ctx, JSValue iterable,
                                           uint32_t out_next)
{
    JSValue iter = JS_GetIterator(ctx, iterable, false);
    JS_FreeValue(ctx, iterable);
    if (JS_IsException(iter))
        return JS_EXCEPTION;
    JSValue next = JS_GetProperty(ctx, iter, JS_ATOM_next);
    if (JS_IsException(next)) {
        JS_FreeValue(ctx, iter);
        return JS_EXCEPTION;
    }
    *(JSValue *)(uintptr_t)out_next = next;
    return iter;
}

/* sp_buf = [iter, next, catch_off]; updates sp_buf[0] even on error. */
QJS_AOT_EXPORT JSValue qjs_rt_for_of_next(JSContext *ctx, JSValue *sp_buf,
                                          uint32_t out_done)
{
    JSValue value = JS_UNDEFINED;
    int done = 1;

    if (likely(!JS_IsUndefined(sp_buf[0]))) {
        value = JS_IteratorNext(ctx, sp_buf[0], sp_buf[1], 0, NULL, &done);
        if (JS_IsException(value))
            done = -1;
        if (done) {
            JS_FreeValue(ctx, sp_buf[0]);
            sp_buf[0] = JS_UNDEFINED;
            if (done < 0)
                return JS_EXCEPTION;
            JS_FreeValue(ctx, value);
            value = JS_UNDEFINED;
        }
    }
    *(JSValue *)(uintptr_t)out_done = js_bool(done);
    return value;
}

/* Consumes res; writes js_bool(done) to *out_done. */
QJS_AOT_EXPORT JSValue qjs_rt_iterator_get_value_done(JSContext *ctx,
                                                      JSValue res,
                                                      uint32_t out_done)
{
    if (!JS_IsObject(res)) {
        JS_FreeValue(ctx, res);
        JS_ThrowTypeError(ctx, "iterator must return an object");
        return JS_EXCEPTION;
    }
    int done = 0;
    JSValue value = JS_IteratorGetCompleteValue(ctx, res, &done);
    JS_FreeValue(ctx, res);
    if (JS_IsException(value))
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_done = js_bool(done);
    return value;
}

/* Consumes iter. */
QJS_AOT_EXPORT int32_t qjs_rt_iterator_close(JSContext *ctx, JSValue iter,
                                             int32_t is_throw)
{
    int ret = 0;
    if (!JS_IsUndefined(iter)) {
        if (!(is_throw && JS_IsUncatchableError(ctx->rt->current_exception))) {
            ret = JS_IteratorClose(ctx, iter, is_throw != 0);
        }
    }
    JS_FreeValue(ctx, iter);
    return ret < 0 ? -1 : 0;
}

/* Borrows iter, consumes val; writes js_bool(ret_flag) to *out_ret. */
QJS_AOT_EXPORT JSValue qjs_rt_iterator_call(JSContext *ctx, JSValueConst iter,
                                            JSValue val, int32_t flags,
                                            uint32_t out_ret)
{
    JSValue method = JS_GetProperty(ctx, iter, (flags & 1) ? JS_ATOM_throw
                                                           : JS_ATOM_return);
    if (JS_IsException(method)) {
        JS_FreeValue(ctx, val);
        return JS_EXCEPTION;
    }
    if (JS_IsUndefined(method) || JS_IsNull(method)) {
        *(JSValue *)(uintptr_t)out_ret = JS_TRUE;
        return val;
    }
    JSValue ret;
    if (flags & 2) {
        ret = JS_CallFree(ctx, method, iter, 0, NULL);
    } else {
        JSValueConst arg = val;
        ret = JS_CallFree(ctx, method, iter, 1, &arg);
    }
    JS_FreeValue(ctx, val);
    if (JS_IsException(ret))
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_ret = JS_FALSE;
    return ret;
}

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
