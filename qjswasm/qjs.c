#include "qjs.h"
#include <stdio.h>
#ifdef __wasi__
#include <wasi/libc.h>
#endif

JSContext *New_QJSContext(JSRuntime *rt)
{
  JSContext *ctx;
  ctx = JS_NewContext(rt);
  js_init_module_std(ctx, "qjs:std");
  js_init_module_os(ctx, "qjs:os");
  js_init_module_bjson(ctx, "qjs:bjson");
  js_set_global_objs(ctx);

  return ctx;
}

static int qjs_interrupt_handler(JSContext *ctx, void *opaque)
{
  (void)ctx;
  QJSRuntime *qjs = (QJSRuntime *)opaque;
  return __atomic_load_n(&qjs->interrupt_flag, __ATOMIC_RELAXED) != 0;
}

QJSRuntime *New_QJS(
    size_t memory_limit,
    size_t max_stack_size,
    size_t gc_threshold)
{
  JSRuntime *runtime;
  JSContext *ctx;

#ifdef QJS_DEBUG_RUNTIME_ADDRESS
  randomize_address_space();
#endif

  QJSRuntime *qjs = (QJSRuntime *)malloc(sizeof(QJSRuntime));
  if (!qjs)
    return NULL;
  qjs->interrupt_flag = 0;

  runtime = JS_NewRuntime();

  if (!runtime)
  {
    free(qjs);
    return NULL;
  }

  JS_SetInterruptHandler(runtime, qjs_interrupt_handler, qjs);

  if (memory_limit > 0)
    JS_SetMemoryLimit(runtime, memory_limit);

  if (gc_threshold > 0)
    JS_SetGCThreshold(runtime, gc_threshold);

  if (max_stack_size > 0)
    JS_SetMaxStackSize(runtime, max_stack_size);

  /* setup the the worker context */
  js_std_set_worker_new_context_func(New_QJSContext);
  /* initialize the standard objects */
  js_std_init_handlers(runtime);
  /* loader for ES6 modules */
  JS_SetModuleLoaderFunc2(runtime, NULL, QJS_ModuleLoader, js_module_check_attributes, NULL);
  /* exit on unhandled promise rejections */
  // JS_SetHostPromiseRejectionTracker(runtime, js_std_promise_rejection_tracker, NULL);

  ctx = New_QJSContext(runtime);
  if (!ctx)
  {
    JS_FreeRuntime(runtime);
    free(qjs);
    return NULL;
  }

  // Initialize QJS_PROXY_VALUE class
  if (init_qjs_proxy_value_class(ctx) < 0)
  {
    JS_FreeContext(ctx);
    JS_FreeRuntime(runtime);
    free(qjs);
    return NULL;
  }

  qjs->runtime = runtime;
  qjs->context = ctx;

  return qjs;
}

void QJS_FreeValue(JSContext *ctx, JSValue val)
{
  JS_FreeValue(ctx, val);
}

void QJS_Free(QJSRuntime *qjs)
{
  JS_FreeContext(qjs->context);
  JS_FreeRuntime(qjs->runtime);
  free(qjs);
}

JSValue QJS_CloneValue(JSContext *ctx, JSValue val)
{
  return JS_DupValue(ctx, val);
}

JSContext *QJS_GetContext(QJSRuntime *qjs)
{
  return qjs->context;
}

void QJS_Configure(
    QJSRuntime *qjs,
    size_t memory_limit,
    size_t max_stack_size,
    size_t gc_threshold)
{
  if (memory_limit > 0)
    JS_SetMemoryLimit(qjs->runtime, memory_limit);
  if (gc_threshold > 0)
    JS_SetGCThreshold(qjs->runtime, gc_threshold);
  if (max_stack_size > 0)
    JS_SetMaxStackSize(qjs->runtime, max_stack_size);
}

void QJS_PrepareSnapshot(QJSRuntime *qjs)
{
  qjs->interrupt_flag = 0;
  JS_RunGC(qjs->runtime);
  fflush(NULL);
#ifdef __wasi__
  __wasilibc_reset_preopens();
#endif
}

uint32_t QJS_GetInterruptFlag(QJSRuntime *qjs)
{
  return (uint32_t)(uintptr_t)&qjs->interrupt_flag;
}

/* QuickJS calls the interrupt handler only every 10000 interrupt checks
 * (bytecode branches and calls, and some native loops). When the checks are
 * far apart, as when each is a long built-in call, setting interrupt_flag
 * alone takes that many checks to stop JavaScript. Go therefore also stores
 * 0 to the counter at this address, so that the next check calls the
 * handler. */
uint32_t QJS_GetInterruptCounter(QJSRuntime *qjs)
{
  return (uint32_t)(uintptr_t)JS_GetInterruptCounter(qjs->context);
}

void QJS_Flush(void)
{
  fflush(NULL);
}
