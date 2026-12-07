#include "qjs.h"
#include <sys/stat.h>
#include <limits.h>
#include <float.h>
#include <math.h>

#ifdef QJS_DEBUG_RUNTIME_ADDRESS
/**
 * Allocates a random-sized block of memory to randomize address space layout.
 * This helps in debugging by ensuring runtime objects are allocated at different
 * addresses on each run, making pointer-related bugs more apparent.
 */
void randomize_address_space(void)
{
    static unsigned int call_counter = 0;
    int stack_variable;

    // Generate entropy from multiple sources for better randomization
    unsigned int entropy = (unsigned int)((uintptr_t)&stack_variable ^ // Stack address (varies per call)
                                          (uintptr_t)time(NULL) ^      // Current time
                                          (uintptr_t)clock() ^         // Clock ticks (higher resolution)
                                          (++call_counter)             // Incremental counter
    );

    // Allocate 1-1024 bytes to perturb the address space
    size_t allocation_size = (entropy % 1024) + 1;
    volatile void *random_allocation = malloc(allocation_size);

    // Note: Intentionally not freeing to affect subsequent allocations
    // Touch the allocated memory to ensure it's not optimized away
    if (random_allocation)
    {
        *((volatile char *)random_allocation) = 0;
    }
}
#endif

// Copied from "quickjs/qjs.c"
#ifndef countof
#define countof(x) (sizeof(x) / sizeof((x)[0]))
#ifndef endof
#define endof(x) ((x) + countof(x))
#endif
#endif

static JSValue js_gc(
    JSContext *ctx,
    JSValue this_val,
    int argc,
    JSValue *argv)
{
    JS_RunGC(JS_GetRuntime(ctx));
    return JS_UNDEFINED;
}

static JSValue js_navigator_get_userAgent(JSContext *ctx, JSValue this_val)
{
    char version[32];
    snprintf(version, sizeof(version), "quickjs-ng/%s", JS_GetVersion());
    return JS_NewString(ctx, version);
}

static const JSCFunctionListEntry global_obj[] = {
    JS_CFUNC_DEF("gc", 0, js_gc),
};

static const JSCFunctionListEntry navigator_proto_funcs[] = {
    JS_CGETSET_DEF2("userAgent", js_navigator_get_userAgent, NULL, JS_PROP_CONFIGURABLE | JS_PROP_ENUMERABLE),
    JS_PROP_STRING_DEF("[Symbol.toStringTag]", "Navigator", JS_PROP_CONFIGURABLE),
};

void js_set_global_objs(JSContext *ctx)
{
    JSValue global = JS_GetGlobalObject(ctx);
    JS_SetPropertyFunctionList(
        ctx,
        global,
        global_obj,
        countof(global_obj));
    JSValue navigator_proto = JS_NewObject(ctx);
    JS_SetPropertyFunctionList(
        ctx,
        navigator_proto,
        navigator_proto_funcs,
        countof(navigator_proto_funcs));
    JSValue navigator = JS_NewObjectProto(ctx, navigator_proto);
    JS_DefinePropertyValueStr(
        ctx,
        global,
        "navigator",
        navigator,
        JS_PROP_CONFIGURABLE | JS_PROP_ENUMERABLE);

    JS_FreeValue(ctx, global);
    JS_FreeValue(ctx, navigator_proto);

    js_std_add_helpers(ctx, 0, 0);

    /* make 'std' and 'os' visible to non module code */
    static const char str[] =
        "import * as bjson from 'qjs:bjson';\n"
        "import * as std from 'qjs:std';\n"
        "import * as os from 'qjs:os';\n"
        "globalThis.bjson = bjson;\n"
        "globalThis.std = std;\n"
        "globalThis.os = os;\n"
        "globalThis.setTimeout = os.setTimeout;\n"
        "globalThis.setInterval = os.setInterval;\n"
        "globalThis.clearTimeout = os.clearTimeout;\n"
        "globalThis.clearInterval = os.clearInterval;\n";

    JSValue val = JS_Eval(ctx, str, sizeof(str) - 1, "<init_global>", JS_EVAL_TYPE_MODULE);
    if (JS_IsException(val))
    {
        js_std_dump_error(ctx);
        exit(1);
    }
    JS_FreeValue(ctx, val);
    JSContext *ctx1;
    while (JS_ExecutePendingJob(JS_GetRuntime(ctx), &ctx1) > 0)
    {
    }
}

bool file_exists(const char *path)
{
    struct stat path_stat;
    // Perform a stat() system call to get information about the path
    if (stat(path, &path_stat) != 0)
    {
        // If stat() returns a non-zero value, an error occurred (e.g., the path doesn't exist)
        return false;
    }
    // Use the S_ISREG macro to check if the path is a regular file
    return S_ISREG(path_stat.st_mode);
}

// Remove trailing slashes from a given path
void remove_trailing_slashes(char *path)
{
    size_t len = strlen(path);
    while (len > 0 && path[len - 1] == '/')
    {
        path[--len] = '\0';
    }
}

/* Allocate a new string by appending `suffix` to `base` */
char *append_suffix(const char *base, const char *suffix)
{
    size_t base_len = strlen(base);
    size_t suffix_len = strlen(suffix);
    char *result = malloc(base_len + suffix_len + 1);
    if (result)
    {
        strcpy(result, base);
        strcat(result, suffix);
    }
    return result;
}

bool input_is_file(QJSEvalOptions opts)
{
    bool has_bytecode = opts.bytecode_buf != NULL;
    bool has_script = opts.buf != NULL && strlen(opts.buf) > 0;
    return !has_bytecode && !has_script;
}

char *detect_entry_point(char *module_name)
{
    char *module_path = strdup(module_name);
    if (!module_path)
        return NULL;

    remove_trailing_slashes(module_path);

    if (file_exists(module_path))
        return module_path;

    // TypeScript code imports a module by the name of its compiled file:
    // "./a.js" for "./a.ts".
    const char *compiled[][2] = {{".js", ".ts"}, {".mjs", ".mts"}};
    for (size_t i = 0; i < sizeof(compiled) / sizeof(compiled[0]); i++)
    {
        if (!js__has_suffix(module_path, compiled[i][0]))
            continue;

        size_t base_len = strlen(module_path) - strlen(compiled[i][0]);
        char *candidate = malloc(base_len + strlen(compiled[i][1]) + 1);
        if (!candidate)
            break;
        memcpy(candidate, module_path, base_len);
        strcpy(candidate + base_len, compiled[i][1]);
        if (file_exists(candidate))
        {
            free(module_path);
            return candidate;
        }
        free(candidate);
    }

    const char *suffixes[] = {".js", ".mjs", ".ts", ".mts", "/index.js", "/index.mjs", "/index.ts", "/index.mts"};
    size_t num_suffixes = sizeof(suffixes) / sizeof(suffixes[0]);

    for (size_t i = 0; i < num_suffixes; i++)
    {
        char *candidate = append_suffix(module_path, suffixes[i]);
        if (!candidate)
            continue; // Allocation failure: skip to next suffix
        if (file_exists(candidate))
        {
            free(module_path);
            return candidate;
        }
        free(candidate);
    }
    free(module_path);

    return module_name;
}

// Results that may not fit in the caller's buffer `buf` of `cap` bytes are
// returned as (ptr << 32 | len): ptr is 0 if the data was copied into buf,
// and otherwise points to memory the caller releases as documented. Failures
// return UINT64_MAX, with the exception left pending.

// Copies data into buf if it fits, or else returns it by pointer.
static uint64_t out_bytes(const void *data, size_t len, void *buf, uint32_t cap)
{
    if (len <= cap)
    {
        memcpy(buf, data, len);
        return len;
    }

    return ((uint64_t)(uintptr_t)data << 32) | (uint32_t)len;
}

static uint64_t out_cstring(JSContext *ctx, const char *str, size_t len, char *buf, uint32_t cap)
{
    if (!str)
        return UINT64_MAX;

    uint64_t res = out_bytes(str, len, buf, cap);
    if (res == len)
        JS_FreeCString(ctx, str);

    return res;
}

// Converts a value to a string like String(val). A string returned by
// pointer is released with JS_FreeCString.
uint64_t QJS_ToStringBuf(JSContext *ctx, JSValueConst val, char *buf, uint32_t cap)
{
    size_t len;
    const char *str = JS_ToCStringLen(ctx, &len, val);
    return out_cstring(ctx, str, len, buf, cap);
}

// Returns the name of an atom. A string returned by pointer is released
// with JS_FreeCString.
uint64_t QJS_AtomToStringBuf(JSContext *ctx, JSAtom atom, char *buf, uint32_t cap)
{
    size_t len;
    const char *str = JS_AtomToCStringLen(ctx, &len, atom);
    return out_cstring(ctx, str, len, buf, cap);
}

// Returns JSON.stringify(val), or "undefined" for values JSON cannot
// represent. A string returned by pointer is released with JS_FreeCString.
uint64_t QJS_JSONStringifyBuf(JSContext *ctx, JSValueConst val, char *buf, uint32_t cap)
{
    JSValue json = JS_JSONStringify(ctx, val, JS_NULL, JS_NULL);
    if (JS_IsException(json))
        return UINT64_MAX;

    size_t len;
    const char *str = JS_ToCStringLen(ctx, &len, json);
    JS_FreeValue(ctx, json);
    return out_cstring(ctx, str, len, buf, cap);
}

// Returns the contents of an ArrayBuffer as (ptr << 32 | len), valid until
// JavaScript runs again, or UINT64_MAX with the exception left pending.
uint64_t QJS_GetArrayBuffer(JSContext *ctx, JSValueConst obj)
{
    size_t len = 0;
    uint8_t *data = JS_GetArrayBuffer(ctx, &len, obj);
    if (!data)
    {
        if (len == 0 && !JS_HasException(ctx))
            return 0;
        return UINT64_MAX;
    }

    return ((uint64_t)(uintptr_t)data << 32) | (uint32_t)len;
}

// Returns the byte range viewed by a TypedArray or DataView as (ptr << 32 | len),
// valid until JavaScript runs again, or UINT64_MAX with the exception left pending.
uint64_t QJS_GetTypedArrayBytes(JSContext *ctx, JSValueConst obj)
{
    size_t offset = 0, length = 0;
    JSValue ab = JS_UNDEFINED;

    if (JS_GetTypedArrayType(obj) >= 0)
    {
        ab = JS_GetTypedArrayBuffer(ctx, obj, &offset, &length, NULL);
        if (JS_IsException(ab))
            return UINT64_MAX;
    }
    else if (JS_IsDataView(obj))
    {
        ab = JS_GetPropertyStr(ctx, obj, "buffer");
        if (JS_IsException(ab))
            return UINT64_MAX;
        JSValue off_v = JS_GetPropertyStr(ctx, obj, "byteOffset");
        if (JS_IsException(off_v))
        {
            JS_FreeValue(ctx, ab);
            return UINT64_MAX;
        }
        JSValue len_v = JS_GetPropertyStr(ctx, obj, "byteLength");
        if (JS_IsException(len_v))
        {
            JS_FreeValue(ctx, off_v);
            JS_FreeValue(ctx, ab);
            return UINT64_MAX;
        }
        int64_t off64 = 0, len64 = 0;
        int err = JS_ToInt64(ctx, &off64, off_v) || JS_ToInt64(ctx, &len64, len_v);
        JS_FreeValue(ctx, off_v);
        JS_FreeValue(ctx, len_v);
        if (err || off64 < 0 || len64 < 0)
        {
            JS_FreeValue(ctx, ab);
            if (!JS_HasException(ctx))
                JS_ThrowRangeError(ctx, "invalid DataView bounds");
            return UINT64_MAX;
        }
        offset = (size_t)off64;
        length = (size_t)len64;
    }
    else
    {
        JS_ThrowTypeError(ctx, "not a TypedArray or DataView");
        return UINT64_MAX;
    }

    size_t ab_len = 0;
    uint8_t *data = JS_GetArrayBuffer(ctx, &ab_len, ab);
    JS_FreeValue(ctx, ab);
    if (!data)
    {
        if (length == 0 && offset == 0 && !JS_HasException(ctx))
            return 0;
        if (!JS_HasException(ctx))
            JS_ThrowTypeError(ctx, "invalid TypedArray buffer");
        return UINT64_MAX;
    }
    if (offset > ab_len || length > ab_len - offset)
    {
        JS_ThrowRangeError(ctx, "TypedArray view out of bounds");
        return UINT64_MAX;
    }
    if (length == 0)
        return 0;

    return ((uint64_t)(uintptr_t)(data + offset) << 32) | (uint32_t)length;
}

// Describes the bytes a TypedArray views, from its internal slots only: no
// JavaScript getter or prototype lookup runs. Writes out[0] = the
// JSTypedArrayEnum kind (0..11), out[1] = the address of the first viewed
// byte in linear memory (0 when the view is empty), out[2] = the byte length
// and out[3] = 1 when the underlying ArrayBuffer is immutable, else 0.
// Returns -1, with no exception left pending, when obj is not a TypedArray
// or its view is detached or out of bounds; 0 on success.
int QJS_GetTypedArrayInfo(JSContext *ctx, JSValueConst obj, uint32_t *out)
{
    int kind = JS_GetTypedArrayType(obj);
    if (kind < 0)
        return -1;

    size_t byte_offset = 0, byte_len = 0, elem = 0;
    JSValue ab = JS_GetTypedArrayBuffer(ctx, obj, &byte_offset, &byte_len, &elem);
    if (JS_IsException(ab))
    {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return -1;
    }

    size_t ab_len = 0;
    uint8_t *data = JS_GetArrayBuffer(ctx, &ab_len, ab);
    int immutable = JS_IsImmutableArrayBuffer(ab) > 0 ? 1 : 0;
    JS_FreeValue(ctx, ab);
    if (!data && JS_HasException(ctx))
    {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return -1;
    }
    if (elem == 0 || byte_offset > ab_len)
        return -1;

    // JS_GetTypedArrayBuffer reports the length a view had when it was
    // created. That is exact for fixed-length views, but a view tracking a
    // resizable buffer follows the buffer: its true length is the rest of
    // the buffer, in whole elements. The two readings differ only when the
    // view is length-tracking and the buffer was resized, or the view is
    // fixed-length and ends before the buffer does. A fixed-length view
    // longer than the rest of the buffer is out of bounds and was rejected
    // above, so a longer recorded length means a tracking view that shrank.
    // A shorter one is resolved by asking whether the element just past it
    // exists, which reads the object's element count without running any
    // JavaScript (obj is a TypedArray, not a Proxy).
    size_t tracked = (ab_len - byte_offset) / elem * elem;
    if (byte_len > tracked)
    {
        byte_len = tracked;
    }
    else if (byte_len < tracked)
    {
        JSAtom next = JS_NewAtomUInt32(ctx, (uint32_t)(byte_len / elem));
        if (next == JS_ATOM_NULL)
        {
            JS_FreeValue(ctx, JS_GetException(ctx));
            return -1;
        }
        int has = JS_GetOwnProperty(ctx, NULL, obj, next);
        JS_FreeAtom(ctx, next);
        if (has < 0)
        {
            JS_FreeValue(ctx, JS_GetException(ctx));
            return -1;
        }
        if (has > 0)
            byte_len = tracked;
    }
    if (!data && byte_len != 0)
        return -1;

    out[0] = (uint32_t)kind;
    out[1] = (data && byte_len != 0) ? (uint32_t)(uintptr_t)(data + byte_offset) : 0;
    out[2] = (uint32_t)byte_len;
    out[3] = (uint32_t)immutable;
    return 0;
}

// QJS_GPN_SKIP_LENGTH makes QJS_GetOwnPropertyAtoms leave out `length`.
#define QJS_GPN_SKIP_LENGTH (1 << 8)

// Returns the atoms of the own properties of obj selected by the JS_GPN_*
// flags and QJS_GPN_SKIP_LENGTH, as uint32 values, with lengths in bytes.
// The caller frees the atoms with QJS_FreeAtoms, and an array returned by
// pointer with free.
uint64_t QJS_GetOwnPropertyAtoms(JSContext *ctx, JSValueConst obj, int flags, uint32_t *buf, uint32_t cap)
{
    cap /= sizeof(uint32_t);

    JSPropertyEnum *tab;
    uint32_t len;
    if (JS_GetOwnPropertyNames(ctx, &tab, &len, obj, flags & ~QJS_GPN_SKIP_LENGTH) < 0)
        return UINT64_MAX;

    uint32_t *atoms = buf;
    if (len > cap)
    {
        atoms = malloc(len * sizeof(uint32_t));
        if (!atoms)
        {
            JS_FreePropertyEnum(ctx, tab, len);
            JS_ThrowOutOfMemory(ctx);
            return UINT64_MAX;
        }
    }

    JSAtom skip = JS_ATOM_NULL;
    if (flags & QJS_GPN_SKIP_LENGTH)
        skip = JS_NewAtom(ctx, "length");

    uint32_t n = 0;
    for (uint32_t i = 0; i < len; i++)
    {
        if (tab[i].atom == skip)
            JS_FreeAtom(ctx, tab[i].atom);
        else
            atoms[n++] = tab[i].atom;
    }

    if (skip != JS_ATOM_NULL)
        JS_FreeAtom(ctx, skip);

    // The atoms now belong to the caller. The array comes from the QuickJS
    // allocator, so it must not be released with free.
    js_free(ctx, tab);

    uint32_t size = n * sizeof(uint32_t);
    return atoms == buf ? size : ((uint64_t)(uintptr_t)atoms << 32) | size;
}

// Frees atoms returned by QJS_GetOwnPropertyAtoms.
void QJS_FreeAtoms(JSContext *ctx, const uint32_t *atoms, uint32_t len)
{
    for (uint32_t i = 0; i < len; i++)
        JS_FreeAtom(ctx, atoms[i]);
}

// Returns the own property names of obj as [count:u32]([len:u32][utf8])*.
// An array returned by pointer is released with free.
uint64_t QJS_GetOwnKeysBuf(JSContext *ctx, JSValueConst obj, int flags, void *buf, uint32_t cap)
{
    JSPropertyEnum *tab;
    uint32_t len;
    if (JS_GetOwnPropertyNames(ctx, &tab, &len, obj, flags & ~QJS_GPN_SKIP_LENGTH) < 0)
        return UINT64_MAX;

    DynBuf b;
    dbuf_init(&b);
    if (dbuf_put(&b, &len, 4))
    {
        JS_FreePropertyEnum(ctx, tab, len);
        JS_ThrowOutOfMemory(ctx);
        dbuf_free(&b);
        return UINT64_MAX;
    }

    for (uint32_t i = 0; i < len; i++)
    {
        size_t slen = 0;
        const char *str = JS_AtomToCStringLen(ctx, &slen, tab[i].atom);
        if (!str)
        {
            JS_FreePropertyEnum(ctx, tab, len);
            dbuf_free(&b);
            return UINT64_MAX;
        }
        uint32_t slen32 = (uint32_t)slen;
        int oom = dbuf_claim(&b, 4 + slen);
        if (!oom)
        {
            dbuf_put(&b, &slen32, 4);
            dbuf_put(&b, str, slen);
        }
        JS_FreeCString(ctx, str);
        if (oom)
        {
            JS_FreePropertyEnum(ctx, tab, len);
            JS_ThrowOutOfMemory(ctx);
            dbuf_free(&b);
            return UINT64_MAX;
        }
    }

    JS_FreePropertyEnum(ctx, tab, len);
    if (b.size <= cap)
    {
        size_t size = b.size;
        memcpy(buf, b.buf, size);
        dbuf_free(&b);
        return size;
    }
    return ((uint64_t)(uintptr_t)b.buf << 32) | (uint32_t)b.size;
}

// Values in bulk. QJS_GetOwnEntries and QJS_GetArrayItems return a header:
//   [count:u32][str_offset:u32]
// followed by fixed 16-byte value records:
//   [val:JSValue(8)][str_len:u32][kind:u32]
// and then at str_offset the concatenated UTF-8 bytes of all string values.
// str_len is QJS_NOT_STRING for non-strings. kind is QJS_GetKind(ctx, val)
// for objects, 0 otherwise. An array returned by pointer is released with free.

#define QJS_NOT_STRING UINT32_MAX

// Appends the record of val (which it takes over) to recs and any UTF-8 bytes to strs.
static int put_value(JSContext *ctx, DynBuf *recs, DynBuf *strs, JSValue val)
{
    uint32_t len32 = QJS_NOT_STRING;
    uint32_t kind = 0;

    if (JS_IsString(val))
    {
        size_t len = 0;
        const char *str = JS_ToCStringLen(ctx, &len, val);
        if (!str || len >= QJS_NOT_STRING)
        {
            if (str)
                JS_FreeCString(ctx, str);
            JS_FreeValue(ctx, val);
            return -1;
        }
        int oom = dbuf_put(strs, str, len);
        JS_FreeCString(ctx, str);
        if (oom)
        {
            JS_ThrowOutOfMemory(ctx);
            JS_FreeValue(ctx, val);
            return -1;
        }
        len32 = (uint32_t)len;
    }
    else if (JS_IsObject(val))
    {
        kind = (uint32_t)QJS_GetKind(ctx, val);
    }

    if (dbuf_claim(recs, 16))
    {
        JS_ThrowOutOfMemory(ctx);
        JS_FreeValue(ctx, val);
        return -1;
    }

    dbuf_put(recs, &val, sizeof(val));
    dbuf_put(recs, &len32, 4);
    dbuf_put(recs, &kind, 4);
    return 0;
}

// Frees the values of the records in recs (up to rec_end), after a failure.
static uint64_t fail_records(JSContext *ctx, DynBuf *recs, DynBuf *strs, size_t rec_end)
{
    for (size_t pos = 8; pos + 16 <= rec_end; pos += 16)
    {
        JSValue val;
        memcpy(&val, recs->buf + pos, sizeof(val));
        JS_FreeValue(ctx, val);
    }
    dbuf_free(recs);
    dbuf_free(strs);
    return UINT64_MAX;
}

static uint64_t out_records(JSContext *ctx, DynBuf *recs, DynBuf *strs, uint32_t n, void *buf, uint32_t cap)
{
    uint32_t str_offset = (uint32_t)recs->size;
    memcpy(recs->buf, &n, 4);
    memcpy(recs->buf + 4, &str_offset, 4);

    size_t total = recs->size + strs->size;
    if (total <= cap)
    {
        memcpy(buf, recs->buf, recs->size);
        if (strs->size > 0)
            memcpy((uint8_t *)buf + recs->size, strs->buf, strs->size);
        dbuf_free(recs);
        dbuf_free(strs);
        return total;
    }

    if (strs->size > 0 && dbuf_put(recs, strs->buf, strs->size))
    {
        JS_ThrowOutOfMemory(ctx);
        return fail_records(ctx, recs, strs, str_offset);
    }
    dbuf_free(strs);
    return ((uint64_t)(uintptr_t)recs->buf << 32) | (uint32_t)recs->size;
}

// Returns the own properties of obj selected like QJS_GetOwnPropertyAtoms,
// as pairs of key and value records. Properties whose getter throws are
// left out.
uint64_t QJS_GetOwnEntries(JSContext *ctx, JSValueConst obj, int flags, void *buf, uint32_t cap)
{
    JSPropertyEnum *tab;
    uint32_t len;
    if (JS_GetOwnPropertyNames(ctx, &tab, &len, obj, flags & ~QJS_GPN_SKIP_LENGTH) < 0)
        return UINT64_MAX;

    JSAtom skip = JS_ATOM_NULL;
    if (flags & QJS_GPN_SKIP_LENGTH)
        skip = JS_NewAtom(ctx, "length");

    DynBuf recs, strs;
    dbuf_init(&recs);
    dbuf_init(&strs);
    uint32_t hdr[2] = {0, 0};
    uint32_t n = 0;
    int ret = dbuf_put(&recs, hdr, sizeof(hdr));
    if (ret)
        JS_ThrowOutOfMemory(ctx);

    for (uint32_t i = 0; i < len && !ret; i++)
    {
        if (tab[i].atom == skip)
            continue;

        JSValue val = JS_GetProperty(ctx, obj, tab[i].atom);
        if (JS_IsException(val))
        {
            JS_FreeValue(ctx, JS_GetException(ctx));
            continue;
        }

        JSValue key = JS_AtomToValue(ctx, tab[i].atom);
        if (JS_IsException(key))
        {
            JS_FreeValue(ctx, val);
            ret = -1;
        }
        else if (put_value(ctx, &recs, &strs, key) < 0)
        {
            JS_FreeValue(ctx, val);
            ret = -1;
        }
        else if (put_value(ctx, &recs, &strs, val) < 0)
            ret = -1; // fail_records frees the key
        else
            n++;
    }

    if (skip != JS_ATOM_NULL)
        JS_FreeAtom(ctx, skip);
    JS_FreePropertyEnum(ctx, tab, len);

    if (ret)
        return fail_records(ctx, &recs, &strs, recs.size);

    return out_records(ctx, &recs, &strs, n, buf, cap);
}

// Returns the elements of the array-like arr, from 0 to its length, as
// value records.
uint64_t QJS_GetArrayItems(JSContext *ctx, JSValueConst arr, void *buf, uint32_t cap)
{
    int64_t len;
    if (JS_GetLength(ctx, arr, &len) < 0)
        return UINT64_MAX;
    if (len > UINT32_MAX)
    {
        JS_ThrowRangeError(ctx, "array too long");
        return UINT64_MAX;
    }

    DynBuf recs, strs;
    dbuf_init(&recs);
    dbuf_init(&strs);
    uint32_t n = (uint32_t)len;
    uint32_t hdr[2] = {n, 0};
    if (dbuf_put(&recs, hdr, sizeof(hdr)))
    {
        JS_ThrowOutOfMemory(ctx);
        return fail_records(ctx, &recs, &strs, recs.size);
    }

    for (uint32_t i = 0; i < n; i++)
    {
        JSValue val = JS_GetPropertyInt64(ctx, arr, i);
        if (JS_IsException(val) || put_value(ctx, &recs, &strs, val) < 0)
            return fail_records(ctx, &recs, &strs, recs.size);
    }

    return out_records(ctx, &recs, &strs, n, buf, cap);
}

// Frees n values.
void QJS_FreeValues(JSContext *ctx, const JSValue *vals, uint32_t n)
{
    for (uint32_t i = 0; i < n; i++)
        JS_FreeValue(ctx, vals[i]);
}

// Kinds of value in the records of QJS_NewObjectFrom
#define QJS_RECORD_VALUE 0  // 8 bytes of a JSValue, taken over
#define QJS_RECORD_STRING 1 // the length of a string as 4 bytes, and its UTF-8

// Returns a new object, or array if is_array is set, with n properties
// defined from the records at p: for objects, the length of the property name as 4
// bytes and its UTF-8, then a kind byte and the value. Takes over the
// values, which it frees on failure.
JSValue QJS_NewObjectFrom(JSContext *ctx, int is_array, const uint8_t *p, uint32_t n)
{
    JSValue obj = is_array ? JS_NewArray(ctx) : JS_NewObject(ctx);
    bool failed = JS_IsException(obj);

    for (uint32_t i = 0; i < n; i++)
    {
        const char *name = NULL;
        uint32_t name_len = 0;
        if (!is_array)
        {
            memcpy(&name_len, p, 4);
            name = (const char *)p + 4;
            p += 4 + name_len;
        }

        JSValue val = JS_UNDEFINED;
        if (*p++ == QJS_RECORD_VALUE)
        {
            memcpy(&val, p, sizeof(val));
            p += sizeof(val);
        }
        else
        {
            uint32_t len;
            memcpy(&len, p, 4);
            if (!failed)
                val = JS_NewStringLen(ctx, (const char *)p + 4, len);
            p += 4 + len;
        }

        if (failed)
        {
            JS_FreeValue(ctx, val);
            continue;
        }

        if (JS_IsException(val))
        {
            failed = true;
            continue;
        }

        // Properties are defined, as by JSON.parse, so that a "__proto__"
        // key or a setter on Object.prototype cannot change the object.
        int ret;
        if (is_array)
            ret = JS_DefinePropertyValueUint32(ctx, obj, i, val, JS_PROP_C_W_E);
        else
        {
            JSAtom atom = JS_NewAtomLen(ctx, name, name_len);
            if (atom == JS_ATOM_NULL)
            {
                JS_FreeValue(ctx, val);
                ret = -1;
            }
            else
            {
                ret = JS_DefinePropertyValue(ctx, obj, atom, val, JS_PROP_C_W_E);
                JS_FreeAtom(ctx, atom);
            }
        }

        if (ret < 0)
            failed = true;
    }

    if (failed)
    {
        JS_FreeValue(ctx, obj);
        return JS_EXCEPTION;
    }

    return obj;
}

// Property access by name. Names are UTF-8 of the given length and need no
// NUL terminator. Setters take over val, after duplicating it if dup is set.

JSValue QJS_GetPropertyLen(JSContext *ctx, JSValueConst obj, const char *name, size_t len)
{
    JSAtom atom = JS_NewAtomLen(ctx, name, len);
    if (atom == JS_ATOM_NULL)
        return JS_EXCEPTION;

    JSValue val = JS_GetProperty(ctx, obj, atom);
    JS_FreeAtom(ctx, atom);
    return val;
}

int QJS_SetPropertyLen(JSContext *ctx, JSValueConst obj, const char *name, size_t len, JSValue val, int dup)
{
    if (dup)
        val = JS_DupValue(ctx, val);

    JSAtom atom = JS_NewAtomLen(ctx, name, len);
    if (atom == JS_ATOM_NULL)
    {
        JS_FreeValue(ctx, val);
        return -1;
    }

    int ret = JS_SetProperty(ctx, obj, atom, val);
    JS_FreeAtom(ctx, atom);
    return ret;
}

int QJS_HasPropertyLen(JSContext *ctx, JSValueConst obj, const char *name, size_t len)
{
    JSAtom atom = JS_NewAtomLen(ctx, name, len);
    if (atom == JS_ATOM_NULL)
        return -1;

    int ret = JS_HasProperty(ctx, obj, atom);
    JS_FreeAtom(ctx, atom);
    return ret;
}

int QJS_DeletePropertyLen(JSContext *ctx, JSValueConst obj, const char *name, size_t len)
{
    JSAtom atom = JS_NewAtomLen(ctx, name, len);
    if (atom == JS_ATOM_NULL)
        return -1;

    int ret = JS_DeleteProperty(ctx, obj, atom, 0);
    JS_FreeAtom(ctx, atom);
    return ret;
}

// Property access by key value, such as a symbol. The setter does not take
// over val.

JSValue QJS_GetPropertyValue(JSContext *ctx, JSValueConst obj, JSValueConst key)
{
    JSAtom atom = JS_ValueToAtom(ctx, key);
    if (atom == JS_ATOM_NULL)
        return JS_EXCEPTION;

    JSValue val = JS_GetProperty(ctx, obj, atom);
    JS_FreeAtom(ctx, atom);
    return val;
}

int QJS_SetPropertyValue(JSContext *ctx, JSValueConst obj, JSValueConst key, JSValueConst val)
{
    JSAtom atom = JS_ValueToAtom(ctx, key);
    if (atom == JS_ATOM_NULL)
        return -1;

    int ret = JS_SetProperty(ctx, obj, atom, JS_DupValue(ctx, val));
    JS_FreeAtom(ctx, atom);
    return ret;
}

int QJS_SetPropertyUint32(JSContext *ctx, JSValueConst obj, uint32_t idx, JSValue val, int dup)
{
    if (dup)
        val = JS_DupValue(ctx, val);

    return JS_SetPropertyUint32(ctx, obj, idx, val);
}

// Conversions. They return 0 when the conversion throws, leaving the
// exception pending.

int64_t QJS_ToInt64(JSContext *ctx, JSValueConst val)
{
    int64_t i64;
    return JS_ToInt64(ctx, &i64, val) ? 0 : i64;
}

int32_t QJS_ToInt32(JSContext *ctx, JSValueConst val)
{
    int32_t i32;
    return JS_ToInt32(ctx, &i32, val) ? 0 : i32;
}

uint32_t QJS_ToUint32(JSContext *ctx, JSValueConst val)
{
    uint32_t u32;
    return JS_ToUint32(ctx, &u32, val) ? 0 : u32;
}

double QJS_ToFloat64(JSContext *ctx, JSValueConst val)
{
    double d;
    return JS_ToFloat64(ctx, &d, val) ? 0.0 : d;
}

// Returns the time of a Date in milliseconds since the epoch, or NaN.
double QJS_ToEpochTime(JSContext *ctx, JSValueConst val)
{
    JSAtom get_time = JS_NewAtom(ctx, "getTime");
    JSValue time = JS_Invoke(ctx, val, get_time, 0, NULL);
    JS_FreeAtom(ctx, get_time);
    double ms = NAN;
    if (JS_IsException(time) || JS_ToFloat64(ctx, &ms, time))
        JS_FreeValue(ctx, JS_GetException(ctx));

    JS_FreeValue(ctx, time);
    return ms;
}

JSValue QJS_ParseJSON(JSContext *ctx, const char *buf)
{
    return JS_ParseJSON(ctx, buf, strlen(buf), "<parse_json>");
}

// Returns the BigInt written in decimal in `digits`, with an optional leading
// minus sign. QuickJS has no API for BigInts beyond 64 bits, so this
// evaluates the literal, which cannot run anything else once validated.
JSValue QJS_NewBigIntDecimal(JSContext *ctx, const char *digits, size_t len)
{
    size_t start = len > 0 && digits[0] == '-';
    if (start == len)
        return JS_ThrowSyntaxError(ctx, "invalid BigInt");
    for (size_t i = start; i < len; i++)
        if (digits[i] < '0' || digits[i] > '9')
            return JS_ThrowSyntaxError(ctx, "invalid BigInt");

    char *src = js_malloc(ctx, len + 2);
    if (!src)
        return JS_EXCEPTION;
    memcpy(src, digits, len);
    src[len] = 'n';
    src[len + 1] = '\0';

    JSValue v = JS_Eval(ctx, src, len + 1, "<bigint>", JS_EVAL_TYPE_GLOBAL);
    js_free(ctx, src);
    return v;
}

// Returns `new globalThis[name](...argv)`, or undefined if there is no such
// constructor.
JSValue QJS_NewGlobal(JSContext *ctx, const char *name, int argc, JSValueConst *argv)
{
    JSValue global = JS_GetGlobalObject(ctx);
    JSValue ctor = JS_GetPropertyStr(ctx, global, name);
    JS_FreeValue(ctx, global);
    if (JS_IsException(ctor))
        return ctor;

    JSValue obj = JS_UNDEFINED;
    if (JS_IsConstructor(ctx, ctor))
        obj = JS_CallConstructor(ctx, ctor, argc, argv);

    JS_FreeValue(ctx, ctor);
    return obj;
}

// Invokes obj[name](...argv) in a single wasm call.
JSValue QJS_InvokeLen(JSContext *ctx, JSValueConst obj, const char *name, size_t len, int argc, JSValueConst *argv)
{
    JSAtom atom = JS_NewAtomLen(ctx, name, len);
    if (atom == JS_ATOM_NULL)
        return JS_EXCEPTION;

    JSValue fn = JS_GetProperty(ctx, obj, atom);
    JS_FreeAtom(ctx, atom);
    if (JS_IsException(fn))
        return fn;

    if (!JS_IsFunction(ctx, fn))
    {
        JS_FreeValue(ctx, fn);
        return JS_ThrowTypeError(ctx, "JS property '%.*s' is not a function", (int)len, name);
    }

    JSValue res = JS_Call(ctx, fn, obj, argc, argv);
    JS_FreeValue(ctx, fn);
    return res;
}

static int put_opt_cstring(JSContext *ctx, DynBuf *b, JSValueConst val)
{
    if (JS_IsUndefined(val))
    {
        uint32_t missing = QJS_NOT_STRING;
        return dbuf_put(b, &missing, 4);
    }
    size_t len = 0;
    const char *str = JS_ToCStringLen(ctx, &len, val);
    if (!str)
    {
        if (JS_HasException(ctx))
            JS_FreeValue(ctx, JS_GetException(ctx));
        uint32_t zero = 0;
        return dbuf_put(b, &zero, 4);
    }
    uint32_t len32 = (uint32_t)len;
    int err = dbuf_claim(b, 4 + len);
    if (!err)
    {
        dbuf_put(b, &len32, 4);
        dbuf_put(b, str, len);
    }
    JS_FreeCString(ctx, str);
    return err;
}

// Extracts Error fields (name, message, stack) or ToString(val) in one call.
// Format:
//   [is_error:u8]
//   if is_error == 0: [msg_len:u32][msg_utf8]
//   if is_error == 1: 3 x ([len:u32][utf8]) for name, message, stack (len == UINT32_MAX if undefined)
uint64_t QJS_GetErrorInfoBuf(JSContext *ctx, JSValueConst err, void *buf, uint32_t cap)
{
    DynBuf b;
    dbuf_init(&b);

    uint8_t is_err = JS_IsError(err) ? 1 : 0;
    if (dbuf_put(&b, &is_err, 1))
        goto oom;

    if (!is_err)
    {
        size_t len = 0;
        const char *str = JS_ToCStringLen(ctx, &len, err);
        if (!str)
        {
            if (JS_HasException(ctx))
                JS_FreeValue(ctx, JS_GetException(ctx));
            uint32_t zero = 0;
            if (dbuf_put(&b, &zero, 4))
                goto oom;
        }
        else
        {
            uint32_t len32 = (uint32_t)len;
            int oom_err = dbuf_claim(&b, 4 + len);
            if (!oom_err)
            {
                dbuf_put(&b, &len32, 4);
                dbuf_put(&b, str, len);
            }
            JS_FreeCString(ctx, str);
            if (oom_err)
                goto oom;
        }
    }
    else
    {
        static const char *const fields[3] = {"name", "message", "stack"};
        for (int i = 0; i < 3; i++)
        {
            JSValue prop = JS_GetPropertyStr(ctx, err, fields[i]);
            if (JS_IsException(prop))
            {
                JS_FreeValue(ctx, JS_GetException(ctx));
                uint32_t missing = QJS_NOT_STRING;
                if (dbuf_put(&b, &missing, 4))
                    goto oom;
                continue;
            }
            int oom_err = put_opt_cstring(ctx, &b, prop);
            JS_FreeValue(ctx, prop);
            if (oom_err)
                goto oom;
        }
    }

    if (b.size <= cap)
    {
        size_t size = b.size;
        memcpy(buf, b.buf, size);
        dbuf_free(&b);
        return size;
    }
    return ((uint64_t)(uintptr_t)b.buf << 32) | (uint32_t)b.size;

oom:
    dbuf_free(&b);
    JS_ThrowOutOfMemory(ctx);
    return UINT64_MAX;
}

void QJS_RunGC(JSContext *ctx)
{
    JS_RunGC(JS_GetRuntime(ctx));
}

// Writes 11 int64_t memory statistics into out.
void QJS_MemoryUsage(JSContext *ctx, int64_t *out)
{
    JSMemoryUsage s;
    JS_ComputeMemoryUsage(JS_GetRuntime(ctx), &s);
    out[0] = s.malloc_size;
    out[1] = s.malloc_limit;
    out[2] = s.memory_used_size;
    out[3] = s.malloc_count;
    out[4] = s.memory_used_count;
    out[5] = s.atom_count;
    out[6] = s.str_count;
    out[7] = s.obj_count;
    out[8] = s.prop_count;
    out[9] = s.array_count;
    out[10] = s.binary_object_size;
}
