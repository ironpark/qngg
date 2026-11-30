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
    const char *str =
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

    QJSEvalOptions opts = {
        .buf = str,
        .filename = "<init_global>",
        .eval_flags = JS_EVAL_TYPE_MODULE};

    JSValue val = QJS_Eval(ctx, opts);
    if (JS_IsException(val))
    {
        js_std_dump_error(ctx);
        exit(1);
    }
    JS_FreeValue(ctx, val);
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
        return UINT64_MAX;

    return ((uint64_t)(uintptr_t)data << 32) | (uint32_t)len;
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

// Values in bulk. QJS_GetOwnEntries and QJS_GetArrayItems return a count as
// 4 bytes followed by that many value records: the JSValue as 8 bytes, which
// the caller frees, then the length of its UTF-8 as 4 bytes and the UTF-8 if
// it is a string, or else 4 bytes of 0xFF. Converting an object to Go then
// takes one call into wasm instead of several for every property. An array
// returned by pointer is released with free.

#define QJS_NOT_STRING UINT32_MAX

// Appends the record of val, which it takes over.
static int put_value(JSContext *ctx, DynBuf *b, JSValue val)
{
    const char *str = NULL;
    size_t len = 0;
    if (JS_VALUE_GET_TAG(val) == JS_TAG_STRING)
    {
        str = JS_ToCStringLen(ctx, &len, val);
        if (!str || len >= QJS_NOT_STRING)
            goto fail;
    }

    if (dbuf_claim(b, sizeof(val) + 4 + len))
    {
        JS_ThrowOutOfMemory(ctx);
        goto fail;
    }

    uint32_t len32 = str ? (uint32_t)len : QJS_NOT_STRING;
    dbuf_put(b, &val, sizeof(val));
    dbuf_put(b, &len32, 4);
    if (str)
    {
        dbuf_put(b, str, len);
        JS_FreeCString(ctx, str);
    }
    return 0;

fail:
    if (str)
        JS_FreeCString(ctx, str);
    JS_FreeValue(ctx, val);
    return -1;
}

// Frees the values of the records in b, after a failure.
static uint64_t fail_records(JSContext *ctx, DynBuf *b)
{
    for (size_t pos = 4; pos + sizeof(JSValue) + 4 <= b->size;)
    {
        JSValue val;
        uint32_t len;
        memcpy(&val, b->buf + pos, sizeof(val));
        memcpy(&len, b->buf + pos + sizeof(val), 4);
        JS_FreeValue(ctx, val);
        pos += sizeof(val) + 4 + (len == QJS_NOT_STRING ? 0 : len);
    }
    dbuf_free(b);
    return UINT64_MAX;
}

static uint64_t out_records(DynBuf *b, uint32_t n, void *buf, uint32_t cap)
{
    memcpy(b->buf, &n, 4);
    if (b->size <= cap)
    {
        size_t size = b->size;
        memcpy(buf, b->buf, size);
        dbuf_free(b);
        return size;
    }

    return ((uint64_t)(uintptr_t)b->buf << 32) | (uint32_t)b->size;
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

    DynBuf b;
    dbuf_init(&b);
    uint32_t n = 0;
    int ret = dbuf_put(&b, &n, 4);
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
        else if (put_value(ctx, &b, key) < 0)
        {
            JS_FreeValue(ctx, val);
            ret = -1;
        }
        else if (put_value(ctx, &b, val) < 0)
            ret = -1; // fail_records frees the key
        else
            n++;
    }

    if (skip != JS_ATOM_NULL)
        JS_FreeAtom(ctx, skip);
    JS_FreePropertyEnum(ctx, tab, len);

    if (ret)
        return fail_records(ctx, &b);

    return out_records(&b, n, buf, cap);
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

    DynBuf b;
    dbuf_init(&b);
    uint32_t n = (uint32_t)len;
    if (dbuf_put(&b, &n, 4))
    {
        JS_ThrowOutOfMemory(ctx);
        return fail_records(ctx, &b);
    }

    for (uint32_t i = 0; i < n; i++)
    {
        JSValue val = JS_GetPropertyInt64(ctx, arr, i);
        if (JS_IsException(val) || put_value(ctx, &b, val) < 0)
            return fail_records(ctx, &b);
    }

    return out_records(&b, n, buf, cap);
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
