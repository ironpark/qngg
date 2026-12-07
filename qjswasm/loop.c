/*
 * The event loop that Eval and Await run: quickjs-libc's loop, which also
 * waits for the async Go calls whose promises Go settles from other
 * goroutines. quickjs-libc is compiled as part of this file so that the loop
 * can use its timers and I/O handlers, which it keeps to itself.
 */
#include "quickjs/quickjs-libc.c"

#ifdef __wasm__
/* Settles the promises of the async Go calls that have finished, first
 * waiting up to timeout_ms (-1: without limit) for one when none has.
 * Returns how many promises it settled. */
__attribute__((import_module("env"), import_name("jsHostWait"))) extern int jsHostWait(int timeout_ms);
/* Returns whether async Go calls have promises left to settle. */
__attribute__((import_module("env"), import_name("jsHostPending"))) extern int jsHostPending(void);
#else
static int jsHostWait(int timeout_ms)
{
    if (timeout_ms > 0) {
        struct timespec ts = {timeout_ms / 1000, (timeout_ms % 1000) * 1000000L};
        nanosleep(&ts, NULL);
    }
    return 0;
}
static int jsHostPending(void) { return 0; }
#endif

/* While async Go calls are pending, I/O handlers are polled at this
 * interval instead of being waited for. */
#define QJS_IO_POLL_MS 10

/* Return values of qjs_os_poll. */
#define QJS_POLL_AGAIN 0
#define QJS_POLL_IDLE (-1)  /* nothing left that could run */
#define QJS_POLL_ERROR (-2) /* a timer or I/O handler threw */

/* Like js_os_poll: runs an expired timer or a ready I/O handler, or waits
 * for one. It also settles the promises of finished async Go calls, and
 * waits for them as it waits for timers. */
static int qjs_os_poll(JSContext *ctx)
{
    JSRuntime *rt = JS_GetRuntime(ctx);
    JSThreadState *ts = js_get_thread_state(rt);
    int min_delay;
    bool go_pending;

    if (jsHostWait(0) > 0)
        return QJS_POLL_AGAIN;

    go_pending = jsHostPending();
    if (!go_pending && !list_empty(&ts->os_rw_handlers)) {
        /* Only timers and I/O can wake the loop: wait for both like
         * quickjs-libc does. */
        if (js_os_poll_internal(ctx, -1, JS_OS_POLL_RUN_TIMERS) == 0)
            return QJS_POLL_AGAIN;
        return JS_HasException(ctx) ? QJS_POLL_ERROR : QJS_POLL_IDLE;
    }

    if (js_os_run_timers(rt, ctx, ts, &min_delay))
        return QJS_POLL_ERROR;
    if (min_delay == 0)
        return QJS_POLL_AGAIN;

    if (!list_empty(&ts->os_rw_handlers)) {
        /* Go calls are pending too, and both cannot be waited for at once:
         * run a ready handler, then wait for Go a little at most. */
        if (js_os_poll_internal(ctx, 0, 0) < 0)
            return QJS_POLL_ERROR;
        if (min_delay < 0 || min_delay > QJS_IO_POLL_MS)
            min_delay = QJS_IO_POLL_MS;
    } else if (min_delay < 0 && !go_pending) {
        return QJS_POLL_IDLE;
    }

    /* Waiting in Go rather than in nanosleep lets the context of the call
     * end the wait. */
    jsHostWait(min_delay);
    return QJS_POLL_AGAIN;
}

/* Runs pending jobs, timers, I/O handlers and async Go calls until none is
 * left, like js_std_loop. Returns whether an exception is pending. */
int qjs_std_loop(JSContext *ctx)
{
    JSRuntime *rt = JS_GetRuntime(ctx);
    JSThreadState *ts = js_get_thread_state(rt);
    JSContext *ctx1;
    int err;

    for (;;) {
        for (;;) {
            err = JS_ExecutePendingJob(rt, &ctx1);
            if (err < 0)
                goto done;
            if (err == 0)
                break;
        }

        js_std_promise_rejection_check(ctx);

        if (!ts->can_js_os_poll || qjs_os_poll(ctx) != QJS_POLL_AGAIN)
            break;
    }
done:
    return JS_HasException(ctx);
}

/* Waits for a promise to settle while running the event loop, like
 * js_std_await, and returns its result, or JS_EXCEPTION if it is rejected.
 * Unlike js_std_await, it runs every pending job before waiting for a timer,
 * and fails instead of spinning forever when nothing is left that could
 * settle the promise. Takes ownership of obj. */
JSValue qjs_std_await(JSContext *ctx, JSValue obj)
{
    JSRuntime *rt = JS_GetRuntime(ctx);
    JSThreadState *ts = js_get_thread_state(rt);
    JSContext *ctx1;
    JSValue ret;
    int err;

    for (;;) {
        switch (JS_PromiseState(ctx, obj)) {
        case JS_PROMISE_FULFILLED:
            ret = JS_PromiseResult(ctx, obj);
            JS_FreeValue(ctx, obj);
            return ret;
        case JS_PROMISE_REJECTED:
            ret = JS_Throw(ctx, JS_PromiseResult(ctx, obj));
            JS_FreeValue(ctx, obj);
            return ret;
        case JS_PROMISE_PENDING:
            break;
        default: /* not a promise */
            return obj;
        }

        err = JS_ExecutePendingJob(rt, &ctx1);
        if (err < 0) {
            /* An uncatchable exception (an interrupt, out of memory or an
             * InternalError) ends the job that would have settled the
             * promise, so it ends the wait too. Other exceptions of jobs
             * are reported like js_std_await does. */
            JSValue exc = JS_GetException(ctx1);
            if (JS_IsUncatchableError(exc)) {
                JS_FreeValue(ctx, obj);
                return JS_Throw(ctx, exc);
            }
            js_std_dump_error1(ctx1, exc);
            JS_FreeValue(ctx1, exc);
        }
        if (err != 0)
            continue;

        js_std_promise_rejection_check(ctx);

        /* A throwing timer or I/O handler leaves its exception pending, as
         * with js_std_await, and the loop goes on. */
        if (ts->can_js_os_poll && qjs_os_poll(ctx) == QJS_POLL_IDLE) {
            JS_FreeValue(ctx, obj);
            return JS_ThrowInternalError(ctx,
                "awaited promise can never settle: no jobs, timers, I/O handlers or Go calls are pending");
        }
    }
}
