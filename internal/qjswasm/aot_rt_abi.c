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

