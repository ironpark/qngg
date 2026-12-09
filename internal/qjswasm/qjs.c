#include "qjs.h"
#include <stdio.h>
#ifdef __wasi__
#include <wasi/libc.h>
#endif

JSContext *New_QJSContext(JSRuntime *rt)
{
  JSContext *ctx;
  ctx = JS_NewContext(rt);
  if (!ctx)
    return NULL;
  js_init_module_std(ctx, "qjs:std");
  js_init_module_os(ctx, "qjs:os");
  js_init_module_bjson(ctx, "qjs:bjson");
  js_set_global_objs(ctx);

  return ctx;
}

#ifdef __wasm__
/* Bounds of the C stack in linear memory, defined by wasm-ld. */
extern unsigned char __stack_low;
extern unsigned char __stack_high;
#endif

/* Stack kept free below the QuickJS stack limit for C code that runs without
 * checking it (libc, the Go bridge helpers) and for throwing the RangeError
 * itself. */
#define QJS_STACK_RED_ZONE (32 * 1024)

/* qjs_stack_limit returns the stack size to give JS_SetMaxStackSize for a
 * requested size, 0 meaning the largest. QuickJS measures its stack from the
 * top captured by JS_NewRuntime and treats any size larger than that address
 * as "no limit"; in wasm the C stack starts at address 0 (stack-first) and is
 * only as large as the linker made it, so an unclamped size, including
 * QuickJS's 1 MiB default, disables the check and lets deep recursion run
 * past the bottom of the stack. */
static size_t qjs_stack_limit(size_t requested)
{
#ifdef __wasm__
  size_t avail = (uintptr_t)&__stack_high - (uintptr_t)&__stack_low;
  size_t max = avail > 2 * QJS_STACK_RED_ZONE ? avail - QJS_STACK_RED_ZONE : avail / 2;

  if (requested == 0 || requested > max)
    return max;
#endif
  return requested;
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

  /* setup the the worker context */
  js_std_set_worker_new_context_func(New_QJSContext);
  /* initialize the standard objects */
  js_std_init_handlers(runtime);
  /* loader for ES6 modules */
  JS_SetModuleLoaderFunc2(runtime, QJS_ModuleNormalize, QJS_ModuleLoader, js_module_check_attributes, NULL);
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

  /* Set last, so that a small limit cannot fail the initialization. The
   * limit is always set: QuickJS's default does not fit the wasm stack. */
  JS_SetMaxStackSize(runtime, qjs_stack_limit(max_stack_size));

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
    JS_SetMaxStackSize(qjs->runtime, qjs_stack_limit(max_stack_size));
}

void QJS_PrepareSnapshot(QJSRuntime *qjs)
{
  qjs->interrupt_flag = 0;
  QJS_SetTierUpThreshold(qjs->context, 0);
  QJS_SetSpeculateThreshold(qjs->context, 0);
  QJS_SetRegExpThreshold(qjs->context, 0);
  JS_RunGC(qjs->runtime);
  QJS_UnbindAllAOT(qjs->context);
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
