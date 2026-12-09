#include "qjs.h"
#include <errno.h>
#include <stdio.h>
#include <string.h>
#include <stdlib.h>
#include <stdbool.h>

#ifdef __wasm__
/* Passes the source code of the file or eval `name` to Config.Transform.
 * Returns undefined to keep the source, the string of the code to compile
 * instead, or an exception. */
__attribute__((import_module("env"), import_name("jsHostTransform"))) extern JSValue jsHostTransform(
    JSContext *ctx, const char *name, size_t name_len, const char *src, size_t src_len);
/* Passes the module name to Config.ModuleLoader / Runtime.SetModuleLoader.
 * is_json is 1 when imported with `{ type: "json" }`, 0 for code modules.
 * Returns undefined to fall back to the filesystem loader, a string of the
 * module source (or raw JSON when is_json != 0), or an exception. */
__attribute__((import_module("env"), import_name("jsHostLoadModule"))) extern JSValue jsHostLoadModule(
    JSContext *ctx, const char *name, size_t name_len, int is_json);
/* Passes base_name and specifier to Runtime.SetModuleNormalizer.
 * Returns undefined to fall back to default normalization, a normalized module
 * name string, or an exception. */
__attribute__((import_module("env"), import_name("jsHostNormalizeModule"))) extern JSValue jsHostNormalizeModule(
    JSContext *ctx, const char *base_name, size_t base_len, const char *name, size_t name_len);
#else
static JSValue jsHostTransform(JSContext *ctx, const char *name, size_t name_len, const char *src,
                               size_t src_len)
{
    return JS_UNDEFINED;
}
static JSValue jsHostLoadModule(JSContext *ctx, const char *name, size_t name_len, int is_json)
{
    return JS_UNDEFINED;
}
static JSValue jsHostNormalizeModule(JSContext *ctx, const char *base_name, size_t base_len,
                                     const char *name, size_t name_len)
{
    return JS_UNDEFINED;
}
#endif

/* Transforms the source code at *src of the file or eval `name` with
 * Config.Transform. Returns 0 if the code is kept, and 1 if *src and *len
 * now point to the code to compile instead, which the caller frees with
 * JS_FreeCString. Returns -1 with an exception pending on failure. */
static int transform_source(JSContext *ctx, const char *name, const char **src, size_t *len)
{
    JSValue code = jsHostTransform(ctx, name, strlen(name), *src, *len);
    if (JS_IsException(code))
        return -1;
    if (JS_IsUndefined(code))
        return 0;

    const char *str = JS_ToCStringLen(ctx, len, code);
    JS_FreeValue(ctx, code);
    if (!str)
        return -1;

    *src = str;
    return 1;
}

/* Detect and load source code from a file or memory.
 * For file input, returns an allocated buffer (caller must free).
 * For in-memory input, returns the provided buffer.
 */
static uint8_t *detect_buf(JSContext *ctx, QJSEvalOptions *opts, size_t *buf_len, bool is_file)
{
    // If the input is a file, load the file into a buffer.
    // The buffer will be freed by the caller.
    // buf_len will be set to the length of the buffer.
    if (is_file)
    {
        if (!opts->filename || opts->filename[0] == '\0')
            return NULL;

        opts->filename = detect_entry_point((char *)opts->filename);
        return js_load_file(ctx, buf_len, opts->filename);
    }
    // If the input is in-memory, return the provided buffer
    // and set the buffer length
    if (opts->buf)
    {
        *buf_len = strlen(opts->buf);
        if (!opts->filename || opts->filename[0] == '\0')
            opts->filename = "<input>";

        return (uint8_t *)opts->buf;
    }
    // If the input is bytecode, return the provided buffer
    // and set the buffer length
    if (opts->bytecode_buf)
    {
        *buf_len = opts->bytecode_len;
        return (uint8_t *)opts->bytecode_buf;
    }

    return NULL;
}

/* Returns a thrown exception for an empty buffer.
 * If buf is non-NULL, this function returns JS_NULL.
 */
static JSValue buf_empty_error(JSContext *ctx, bool is_file, QJSEvalOptions *opts)
{
    if (JS_HasException(ctx))
        return JS_Throw(ctx, JS_GetException(ctx));

    if (errno != 0)
        return JS_ThrowReferenceError(ctx, "%s: %s", strerror(errno), opts->filename);

    if (is_file)
    {
        if (!opts->filename || opts->filename[0] == '\0')
            return JS_ThrowReferenceError(ctx, "filename is required for file evaluation");
        else
            return JS_ThrowReferenceError(ctx, "could not load file: %s", opts->filename);
    }

    return JS_ThrowReferenceError(ctx, "in-memory buffer/bytecode is required for evaluation");
}

/* Reads bytecode, or compiles source with flags, which evaluates it unless
 * they include JS_EVAL_FLAG_COMPILE_ONLY. */
static JSValue load_buf(JSContext *ctx, QJSEvalOptions opts, int flags)
{
    bool is_file = input_is_file(opts);
    size_t buf_len = 0;
    uint8_t *buf = detect_buf(ctx, &opts, &buf_len, is_file);
    if (buf == NULL)
        return buf_empty_error(ctx, is_file, &opts);

    JSValue module_val;
    if (opts.bytecode_buf != NULL)
    {
        module_val = JS_ReadObject(ctx, opts.bytecode_buf, opts.bytecode_len, JS_READ_OBJ_BYTECODE);
        if (JS_IsException(module_val))
        {
            if (is_file)
                js_free(ctx, buf);
            return JS_Throw(ctx, JS_GetException(ctx));
        }
    }
    else
    {
        const char *src = (const char *)buf;
        size_t src_len = buf_len;
        int transformed = transform_source(ctx, opts.filename, &src, &src_len);
        if (transformed < 0)
            module_val = JS_EXCEPTION;
        else
            module_val = JS_Eval(ctx, src, src_len, opts.filename, flags);
        if (transformed > 0)
            JS_FreeCString(ctx, src);

        if (JS_IsException(module_val))
        {
            if (is_file)
                js_free(ctx, buf);
            return JS_Throw(ctx, JS_GetException(ctx));
        }
    }

    if (is_file)
        js_free(ctx, buf);

    return module_val;
}

/* Parse raw JSON text and create a synthetic ES module exporting it as default. */
static JSModuleDef *compile_json_module(JSContext *ctx, const char *module_name,
                                        const char *buf, size_t buf_len, bool is_file)
{
    JSModuleDef *m;
    JSValue json_val, func_val;

    /* Parse and strictly validate the JSON content (never executes JS). */
    json_val = JS_ParseJSON(ctx, buf, buf_len, module_name);
    if (JS_IsException(json_val))
        return NULL;

    /* Create a synthetic module source that exports the parsed JSON */
    const char *module_source_template =
        "const __json_data__ = %s;\n"
        "export default __json_data__;\n";

    /* Convert JSON to string */
    JSValue json_str = JS_JSONStringify(ctx, json_val, JS_NULL, JS_NULL);
    if (JS_IsException(json_str))
    {
        JS_FreeValue(ctx, json_val);
        return NULL;
    }

    const char *json_string = JS_ToCString(ctx, json_str);
    if (!json_string)
    {
        JS_FreeValue(ctx, json_val);
        JS_FreeValue(ctx, json_str);
        return NULL;
    }

    /* Create the module source */
    size_t source_len = strlen(module_source_template) + strlen(json_string) + 1;
    char *module_source = malloc(source_len);
    if (!module_source)
    {
        JS_FreeCString(ctx, json_string);
        JS_FreeValue(ctx, json_str);
        JS_FreeValue(ctx, json_val);
        return NULL;
    }
    snprintf(module_source, source_len, module_source_template, json_string);

    /* Compile the module */
    func_val = JS_Eval(ctx, module_source, strlen(module_source), module_name,
                       JS_EVAL_TYPE_MODULE | JS_EVAL_FLAG_COMPILE_ONLY);

    /* Cleanup */
    free(module_source);
    JS_FreeCString(ctx, json_string);
    JS_FreeValue(ctx, json_str);
    JS_FreeValue(ctx, json_val);

    if (JS_IsException(func_val))
        return NULL;

    /* Set import.meta */
    if (js_module_set_import_meta(ctx, func_val, is_file, false) < 0)
    {
        JS_FreeValue(ctx, func_val);
        return NULL;
    }

    /* Return the compiled module */
    m = JS_VALUE_GET_PTR(func_val);
    JS_FreeValue(ctx, func_val);
    return m;
}

/* Create a JSON module from a file with the parsed JSON as default export */
static JSModuleDef *js_module_loader_json(JSContext *ctx, const char *module_name)
{
    size_t buf_len;
    uint8_t *buf = js_load_file(ctx, &buf_len, module_name);
    if (!buf)
    {
        JS_ThrowReferenceError(ctx, "could not load JSON module filename '%s'", module_name);
        return NULL;
    }

    JSModuleDef *m = compile_json_module(ctx, module_name, (const char *)buf, buf_len, true);
    js_free(ctx, buf);
    return m;
}

/* Whether an import with these attributes imports code, rather than JSON,
 * text or bytes. */
static bool imports_code(JSContext *ctx, JSValueConst attributes)
{
    if (!JS_IsObject(attributes))
        return true;

    JSValue type = JS_GetPropertyStr(ctx, attributes, "type");
    bool code = JS_IsUndefined(type);
    JS_FreeValue(ctx, type);
    return code;
}

/* Whether an import with these attributes imports JSON explicitly. */
static bool imports_json(JSContext *ctx, JSValueConst attributes)
{
    if (!JS_IsObject(attributes))
        return false;

    JSValue type = JS_GetPropertyStr(ctx, attributes, "type");
    bool is_json = false;
    if (JS_IsString(type))
    {
        const char *str = JS_ToCString(ctx, type);
        if (str)
        {
            is_json = strcmp(str, "json") == 0;
            JS_FreeCString(ctx, str);
        }
    }
    JS_FreeValue(ctx, type);
    return is_json;
}

/* Default QuickJS module filename normalization, matching
 * js_default_module_normalize_name in quickjs.c. */
static char *qjs_default_module_normalize_name(JSContext *ctx, const char *base_name, const char *name)
{
    char *filename, *p;
    const char *r;
    int cap;
    int len;

    if (name[0] != '.')
        return js_strdup(ctx, name);

    r = strrchr(base_name, '/');
    if (r)
        len = (int)(r - base_name);
    else
        len = 0;

    cap = len + (int)strlen(name) + 2;
    filename = js_malloc(ctx, cap);
    if (!filename)
        return NULL;
    memcpy(filename, base_name, len);
    filename[len] = '\0';

    r = name;
    for (;;)
    {
        if (r[0] == '.' && r[1] == '/')
        {
            r += 2;
        }
        else if (r[0] == '.' && r[1] == '.' && r[2] == '/')
        {
            if (filename[0] == '\0')
                break;
            p = strrchr(filename, '/');
            if (!p)
                p = filename;
            else
                p++;
            if (!strcmp(p, ".") || !strcmp(p, ".."))
                break;
            if (p > filename)
                p--;
            *p = '\0';
            r += 3;
        }
        else
        {
            break;
        }
    }
    if (filename[0] != '\0')
        js__pstrcat(filename, cap, "/");
    js__pstrcat(filename, cap, r);
    return filename;
}

char *QJS_ModuleNormalize(JSContext *ctx, const char *base_name, const char *name, void *opaque)
{
    (void)opaque;
    const char *b = base_name ? base_name : "";
    const char *n = name ? name : "";

    JSValue res = jsHostNormalizeModule(ctx, b, strlen(b), n, strlen(n));
    if (JS_IsException(res))
        return NULL;
    if (!JS_IsUndefined(res))
    {
        size_t len = 0;
        const char *str = JS_ToCStringLen(ctx, &len, res);
        JS_FreeValue(ctx, res);
        if (!str)
            return NULL;
        char *out = js_malloc(ctx, len + 1);
        if (!out)
        {
            JS_FreeCString(ctx, str);
            return NULL;
        }
        memcpy(out, str, len + 1);
        JS_FreeCString(ctx, str);
        return out;
    }

    return qjs_default_module_normalize_name(ctx, b, n);
}

/* Compiles module source code (after Config.Transform) into a JSModuleDef. */
static JSModuleDef *compile_module_code(JSContext *ctx, const char *module_name,
                                        const char *src, size_t src_len, bool is_file)
{
    int transformed = transform_source(ctx, module_name, &src, &src_len);
    JSValue val = JS_EXCEPTION;
    if (transformed >= 0)
        val = JS_Eval(ctx, src, src_len, module_name, JS_EVAL_TYPE_MODULE | JS_EVAL_FLAG_COMPILE_ONLY);
    if (transformed > 0)
        JS_FreeCString(ctx, src);

    if (JS_IsException(val))
        return NULL;

    if (js_module_set_import_meta(ctx, val, is_file, false) < 0)
    {
        JS_FreeValue(ctx, val);
        return NULL;
    }

    // The module is referenced by the context, so this reference is freed.
    JSModuleDef *m = JS_VALUE_GET_PTR(val);
    JS_FreeValue(ctx, val);
    return m;
}

/* Loads the JavaScript module module_name, transformed by Config.Transform */
static JSModuleDef *js_module_loader_code(JSContext *ctx, const char *module_name)
{
    size_t buf_len;
    uint8_t *buf = js_load_file(ctx, &buf_len, module_name);
    if (!buf)
    {
        JS_ThrowReferenceError(ctx, "could not load module filename '%s'", module_name);
        return NULL;
    }

    JSModuleDef *m = compile_module_code(ctx, module_name, (const char *)buf, buf_len, true);
    js_free(ctx, buf);
    return m;
}

/* Module loader with support for Config.ModuleLoader, appending common suffixes,
 * JSON modules and Config.Transform */
JSModuleDef *QJS_ModuleLoader(JSContext *ctx, const char *module_name, void *opaque,
                              JSValueConst attributes)
{
    bool is_code = imports_code(ctx, attributes);
    bool is_json = !is_code && imports_json(ctx, attributes);
    if (is_code || is_json)
    {
        JSValue host_src = jsHostLoadModule(ctx, module_name, strlen(module_name), is_json ? 1 : 0);
        if (JS_IsException(host_src))
            return NULL;
        if (!JS_IsUndefined(host_src))
        {
            size_t src_len = 0;
            const char *src = JS_ToCStringLen(ctx, &src_len, host_src);
            JS_FreeValue(ctx, host_src);
            if (!src)
                return NULL;
            JSModuleDef *m;
            if (is_json)
                m = compile_json_module(ctx, module_name, src, src_len, false);
            else
                m = compile_module_code(ctx, module_name, src, src_len, false);
            JS_FreeCString(ctx, src);
            return m;
        }
    }

    module_name = detect_entry_point((char *)module_name);
    if (!module_name)
        return NULL;

    /* Check if it's a JSON module */
    if (js__has_suffix(module_name, ".json"))
    {
        return js_module_loader_json(ctx, module_name);
    }

    if (imports_code(ctx, attributes))
        return js_module_loader_code(ctx, module_name);

    return js_module_loader(ctx, module_name, opaque, attributes);
}

static JSValue qjs_prepare_module(JSContext *ctx, JSValue module_val, bool is_file);
static JSValue qjs_eval_module_value(JSContext *ctx, JSValue module_val);

/* Loads a module, compiles it (with import.meta support), and resolves it */
JSValue QJS_Load(JSContext *ctx, QJSEvalOptions opts)
{
    if ((opts.eval_flags & JS_EVAL_TYPE_MASK) != JS_EVAL_TYPE_MODULE)
        return JS_ThrowTypeError(ctx, "load only supports module evaluation");

    int eval_flags = (opts.eval_flags ? opts.eval_flags : JS_EVAL_TYPE_MODULE);
    eval_flags |= JS_EVAL_TYPE_MODULE | JS_EVAL_FLAG_COMPILE_ONLY;

    JSValue module_val = load_buf(ctx, opts, eval_flags);
    if (JS_IsException(module_val))
        return JS_Throw(ctx, JS_GetException(ctx));

    return qjs_prepare_module(ctx, module_val, input_is_file(opts));
}

/* Resolves the imports of module_val, a module JS_Eval compiled or
 * JS_ReadObject read, and sets up its import.meta. It takes ownership of
 * module_val; on success, the module stays in the context's list. */
static JSValue qjs_prepare_module(JSContext *ctx, JSValue module_val, bool is_file)
{
    if (JS_VALUE_GET_TAG(module_val) != JS_TAG_MODULE)
    {
        JS_FreeValue(ctx, module_val);
        return JS_ThrowTypeError(ctx, "is not a module");
    }

    if (JS_ResolveModule(ctx, module_val) != 0)
    {
        JSValue ex = JS_HasException(ctx) ? JS_Throw(ctx, JS_GetException(ctx))
                                          : JS_ThrowTypeError(ctx, "resolve module failed");
        JS_FreeValue(ctx, module_val);
        return ex;
    }

    if (js_module_set_import_meta(ctx, module_val, is_file, true) < 0)
    {
        JSValue ex = JS_Throw(ctx, JS_GetException(ctx));
        JS_FreeValue(ctx, module_val);
        return ex;
    }

    return module_val;
}

/* Evaluates a module with support for promises and default exports */
static JSValue qjs_eval_module(JSContext *ctx, QJSEvalOptions opts)
{
    JSValue module_val = QJS_Load(ctx, opts);
    if (JS_IsException(module_val))
        return module_val;

    return qjs_eval_module_value(ctx, module_val);
}

/* Evaluates the prepared module module_val, giving its default export, or
 * else the result of its evaluation. */
static JSValue qjs_eval_module_value(JSContext *ctx, JSValue module_val)
{
    JSValue result = JS_EvalFunction(ctx, module_val);
    if (JS_IsPromise(result))
        result = qjs_std_await(ctx, result);

    qjs_std_loop(ctx);
    if (JS_IsException(result))
        return JS_Throw(ctx, JS_GetException(ctx));

    JSModuleDef *module_def = JS_VALUE_GET_PTR(module_val);
    JSValue ns = JS_GetModuleNamespace(ctx, module_def);
    JSAtom default_atom = JS_NewAtom(ctx, "default");
    JSValue default_export = JS_GetProperty(ctx, ns, default_atom);
    JS_FreeAtom(ctx, default_atom);
    JS_FreeValue(ctx, ns);

    if (!JS_IsUndefined(default_export))
    {
        JS_FreeValue(ctx, result);
        return default_export;
    }

    JS_FreeValue(ctx, default_export);
    return result;
}

/* Evaluates bytecode from QJS_Compile. The bytecode records whether it is
 * a module, or a script that uses top-level await (async_global), so the
 * flags it was compiled with need not be given again. */
static JSValue qjs_eval_bytecode(JSContext *ctx, QJSEvalOptions opts, bool *async_global)
{
    *async_global = false;

    JSValue obj = load_buf(ctx, opts, 0);
    if (JS_IsException(obj))
        return obj;

    if (JS_VALUE_GET_TAG(obj) == JS_TAG_MODULE)
    {
        JSValue module_val = qjs_prepare_module(ctx, obj, false);
        if (JS_IsException(module_val))
            return module_val;

        return qjs_eval_module_value(ctx, module_val);
    }

    *async_global = JS_IsAsyncFunctionBytecode(obj);

    /* JS_EvalFunction takes ownership of obj, even when it throws. */
    JSValue result = JS_EvalFunction(ctx, obj);
    if (JS_IsException(result))
        return JS_Throw(ctx, JS_GetException(ctx));

    return result;
}

/* Evaluates code (as a module or global script) with promise handling */
JSValue QJS_Eval(JSContext *ctx, QJSEvalOptions opts)
{
    bool is_module = (opts.eval_flags & JS_EVAL_TYPE_MASK) == JS_EVAL_TYPE_MODULE;
    // A script run with JS_EVAL_FLAG_ASYNC evaluates to a promise of
    // { value: <result> }, which is unwrapped below.
    bool async_global = (opts.eval_flags & JS_EVAL_TYPE_MASK) == JS_EVAL_TYPE_GLOBAL &&
                        (opts.eval_flags & JS_EVAL_FLAG_ASYNC);
    JSValue result;

    // Compiling runs no code: return the compiled function or module as is.
    if (opts.eval_flags & JS_EVAL_FLAG_COMPILE_ONLY)
        return load_buf(ctx, opts, opts.eval_flags);

    if (opts.bytecode_buf)
        result = qjs_eval_bytecode(ctx, opts, &async_global);
    else if (!is_module)
        result = load_buf(ctx, opts, opts.eval_flags);
    else
        result = qjs_eval_module(ctx, opts);

    if (JS_IsException(result))
        return JS_Throw(ctx, JS_GetException(ctx));

    if (JS_IsPromise(result))
        result = qjs_std_await(ctx, result);

    qjs_std_loop(ctx);
    if (JS_HasException(ctx))
        return JS_Throw(ctx, JS_GetException(ctx));

    if (async_global)
    {
        JSAtom value_atom = JS_NewAtom(ctx, "value");
        JSValue value = JS_GetProperty(ctx, result, value_atom);
        JS_FreeAtom(ctx, value_atom);
        JS_FreeValue(ctx, result);
        result = value;
    }

    return result;
}

/* Evaluates a previously compiled JS_TAG_FUNCTION_BYTECODE or JS_TAG_MODULE
 * value (taking ownership of obj) with full promise/event-loop parity. */
JSValue QJS_EvalLoaded(JSContext *ctx, JSValue obj)
{
    if (JS_IsException(obj))
        return JS_Throw(ctx, JS_GetException(ctx));

    if (JS_VALUE_GET_TAG(obj) == JS_TAG_MODULE)
    {
        JSValue module_val = qjs_prepare_module(ctx, obj, false);
        if (JS_IsException(module_val))
            return module_val;

        return qjs_eval_module_value(ctx, module_val);
    }

    bool async_global = JS_IsAsyncFunctionBytecode(obj);
    JSValue result = JS_EvalFunction(ctx, obj);
    if (JS_IsException(result))
        return JS_Throw(ctx, JS_GetException(ctx));

    if (JS_IsPromise(result))
        result = qjs_std_await(ctx, result);

    qjs_std_loop(ctx);
    if (JS_HasException(ctx))
        return JS_Throw(ctx, JS_GetException(ctx));

    if (async_global)
    {
        JSAtom value_atom = JS_NewAtom(ctx, "value");
        JSValue value = JS_GetProperty(ctx, result, value_atom);
        JS_FreeAtom(ctx, value_atom);
        JS_FreeValue(ctx, result);
        result = value;
    }

    return result;
}

/* Evaluates a module and returns its module namespace object.
 * When sync_only is non-zero, throws a TypeError if the module graph uses
 * top-level await (its evaluation promise remains pending synchronously). */
JSValue QJS_EvalModuleNS(JSContext *ctx, QJSEvalOptions opts, int sync_only)
{
    JSValue module_val = QJS_Load(ctx, opts);
    if (JS_IsException(module_val))
        return module_val;

    JSModuleDef *module_def = JS_VALUE_GET_PTR(module_val);
    JSValue result = JS_EvalFunction(ctx, module_val);
    if (JS_IsException(result))
        return JS_Throw(ctx, JS_GetException(ctx));

    if (sync_only)
    {
        if (JS_IsPromise(result))
        {
            JSPromiseStateEnum state = JS_PromiseState(ctx, result);
            if (state == JS_PROMISE_REJECTED)
            {
                JSValue reason = JS_PromiseResult(ctx, result);
                JS_PromiseMarkAsHandled(ctx, result);
                JS_FreeValue(ctx, result);
                return JS_Throw(ctx, reason);
            }
            if (state == JS_PROMISE_PENDING)
            {
                JS_PromiseMarkAsHandled(ctx, result);
                JS_FreeValue(ctx, result);
                return JS_ThrowTypeError(
                    ctx,
                    "ERR_REQUIRE_ASYNC_MODULE: cannot require() an ES module with top-level await");
            }
        }
        JS_FreeValue(ctx, result);
        return JS_GetModuleNamespace(ctx, module_def);
    }

    if (JS_IsPromise(result))
        result = qjs_std_await(ctx, result);

    qjs_std_loop(ctx);
    if (JS_IsException(result))
        return JS_Throw(ctx, JS_GetException(ctx));
    if (JS_HasException(ctx))
    {
        JS_FreeValue(ctx, result);
        return JS_Throw(ctx, JS_GetException(ctx));
    }

    JS_FreeValue(ctx, result);
    return JS_GetModuleNamespace(ctx, module_def);
}

/*
 * Compiles code (as a module or global script) to bytecode, returned as
 * (ptr << 32 | len). The caller releases the bytecode with js_free. On
 * failure, UINT64_MAX is returned with the exception left pending.
 */
uint64_t QJS_Compile(JSContext *ctx, QJSEvalOptions opts)
{
    opts.eval_flags = opts.eval_flags ? opts.eval_flags : JS_EVAL_TYPE_GLOBAL;
    opts.eval_flags |= JS_EVAL_FLAG_COMPILE_ONLY;

    /* Only compile: QJS_Eval would run the job loop and, with
     * JS_EVAL_FLAG_ASYNC, replace the compiled function with its "value"
     * property, which is undefined. */
    JSValue val = load_buf(ctx, opts, opts.eval_flags);
    if (JS_IsException(val))
        return UINT64_MAX;

    size_t len = 0;
    uint8_t *bytecode = JS_WriteObject(ctx, &len, val, JS_WRITE_OBJ_BYTECODE);
    JS_FreeValue(ctx, val);
    if (!bytecode)
        return UINT64_MAX;

    return ((uint64_t)(uintptr_t)bytecode << 32) | (uint32_t)len;
}
