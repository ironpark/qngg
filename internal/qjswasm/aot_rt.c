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

/* Fixed 16-byte per-site inline cache slot (populated in Phase 3). */
#define QJS_AOT_PROP_IC_SIZE 16u

/* Dispatches a bytecode function with aot_slot != 0 via Wasm call_indirect. */
static JSValue qjs_aot_dispatch(JSFunctionBytecode *b, JSValueConst func_obj,
                                JSValueConst this_obj, int argc,
                                JSValueConst *argv, int flags)
{
    JSContext *ctx = b->realm;
    JSRuntime *rt = ctx->rt;
    JSStackFrame sf;
    JSValue ret;

    if (js_check_stack_overflow(rt, 0))
        return JS_ThrowStackOverflow(ctx);

    sf.prev_frame = rt->current_stack_frame;
    sf.cur_func = unsafe_unconst(func_obj);
    sf.arg_buf = (JSValue *)argv;
    sf.var_buf = NULL;
    sf.var_refs = NULL;
    sf.cur_pc = (b->byte_code_buf && b->byte_code_len > 0)
                    ? b->byte_code_buf + 1
                    : NULL;
    sf.var_ref_count = 0;
    sf.arg_count = (uint16_t)argc;
    sf.is_strict_mode = b->is_strict_mode;
    sf.is_constructor = (flags & JS_CALL_FLAG_CONSTRUCTOR) != 0;
    sf.cur_sp = NULL;
    sf.cur_gc_obj = NULL;
    rt->current_stack_frame = &sf;

    ret = ((JSAOTFunc)(uintptr_t)b->aot_slot)(
        ctx, func_obj, this_obj, argc, argv, b->aot_ic);

    if (unlikely(JS_IsException(ret))) {
        if (needs_backtrace(rt->current_exception) ||
            JS_IsUndefined(ctx->error_back_trace)) {
            build_backtrace(ctx, rt->current_exception, JS_UNDEFINED,
                            NULL, 0, 0, 0);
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

    QJS_ABI_NUM_FIELDS             = 77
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
    uint32_t fast_array_off = 0, fast_array_mask = 0;
    uint32_t extensible_off = 0, extensible_mask = 0;
    uint32_t is_exotic_off = 0, is_exotic_mask = 0;
    uint32_t std_arr_proto_off = 0, std_arr_proto_mask = 0;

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

    memset(&ctx_probe, 0, sizeof(ctx_probe));
    ctx_probe.std_array_prototype = 1;
    qjs_find_set_bit(&ctx_probe, sizeof(ctx_probe), &std_arr_proto_off, &std_arr_proto_mask);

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
    f[QJS_ABI_SHAPE_OFF_SHAPE_ID]     = 0; /* populated in Phase 3 */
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
    f[QJS_ABI_RT_OFF_PROTO_EPOCH]     = 0; /* populated in Phase 3 */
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

    uint64_t h = qjs_abi_fnv1a(f, QJS_ABI_NUM_FIELDS);
    f[QJS_ABI_HASH_LO] = (uint32_t)h;
    f[QJS_ABI_HASH_HI] = (uint32_t)(h >> 32);

    uint32_t n = cap < QJS_ABI_NUM_FIELDS ? cap : QJS_ABI_NUM_FIELDS;
    memcpy(out, f, n * sizeof(uint32_t));
    return QJS_ABI_NUM_FIELDS;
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
    b->aot_slot = table_slot;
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

QJS_AOT_EXPORT uint32_t QJS_UnbindAllAOT(JSContext *ctx)
{
    JSRuntime *rt = ctx->rt;
    struct list_head *el;
    uint32_t count = 0;

    list_for_each(el, &rt->gc_obj_list) {
        JSGCObjectHeader *p = list_entry(el, JSGCObjectHeader, link);
        if (JS_GC_TYPE(p) == JS_GC_OBJ_TYPE_FUNCTION_BYTECODE) {
            JSFunctionBytecode *b = (JSFunctionBytecode *)p;
            if (b->aot_slot != 0 || b->aot_ic != NULL) {
                if (b->aot_slot != 0)
                    count++;
                b->aot_slot = 0;
                if (b->aot_ic) {
                    js_free_rt(rt, b->aot_ic);
                    b->aot_ic = NULL;
                }
            }
        }
    }
    return count;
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
