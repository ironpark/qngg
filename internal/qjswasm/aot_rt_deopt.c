/*
 * Mid-function deopt: resume a compiled function's call in the bytecode
 * interpreter at an instruction boundary.
 *
 * Compiled code spills its frame state (arguments, variables and operand
 * stack, in the interpreter's representation) into a buffer and calls
 * qjs_rt_deopt_resume, which rebuilds an interpreter frame with the layout
 * async_func_init() gives generators and resumes JS_CallInternal at the
 * instruction through its generator path (JS_CALL_FLAG_GENERATOR). The call's
 * result (or JS_EXCEPTION) becomes the compiled function's result.
 *
 * Only the baseline compiler's deopt stress mode (QNGG_AOT_DEOPT_STRESS)
 * calls these helpers today: it is the M0 experiment that validates the
 * resume path before an optimizing tier depends on it (docs/mir-plan.md).
 */

/* Counters of QJSDeoptStress.stats. Keep in sync with aot/deopt_stress.go. */
enum {
    QJS_DEOPT_STAT_CHECKS,           /* stress checks executed */
    QJS_DEOPT_STAT_RESUMES,          /* qjs_rt_deopt_resume calls */
    QJS_DEOPT_STAT_VARREFS,          /* frame had captured variables */
    QJS_DEOPT_STAT_VARREF_SHARED,    /* a var_ref still referenced by a closure was attached */
    QJS_DEOPT_STAT_GOSUB,            /* inside a cloned finally block */
    QJS_DEOPT_STAT_CTOR_BEFORE_SUPER,/* derived constructor, this uninitialized */
    QJS_DEOPT_STAT_CTOR_AFTER_SUPER, /* derived constructor, this initialized */
    QJS_DEOPT_STAT_FOR_OF,           /* operand stack holds a for-of iterator */
    QJS_DEOPT_STAT_FOR_IN,           /* operand stack holds a for-in enumerator */
    QJS_DEOPT_STAT_TRY,              /* operand stack holds a catch offset */
    QJS_DEOPT_STAT_CATCH_HANDLER,    /* inside a catch handler */
    QJS_DEOPT_STAT_ENTRY_INTERRUPT,  /* JS_CallInternal polled an interrupt before entering */
    QJS_DEOPT_STAT_EXCEPTION,        /* the resumed call ended with an exception */
    QJS_DEOPT_STAT_NESTED,           /* a resumed call called compiled code that deopted */
    QJS_DEOPT_STAT_FAST_ABI,         /* from a fast-ABI body */
    QJS_DEOPT_STAT_UNLINKED,         /* the compiled frame was unlinked */
    QJS_DEOPT_STAT_DISPATCHER,       /* from a dispatcher-mode (irreducible) body */
    QJS_DEOPT_STAT_CTOR,             /* constructor call (new_target defined) */
    QJS_DEOPT_STAT_MAPPED_ARGS,      /* function builds a mapped arguments object */
    QJS_DEOPT_STAT_GOTO,             /* at a goto, resumed at its target */
    QJS_DEOPT_STAT_EXTRA_ARGS,       /* argc > arg_count */
    QJS_DEOPT_STAT_STACK_OVERFLOW,   /* stack overflow before entering */
    QJS_DEOPT_STAT_COUNT,
};

/* Site flags compiled code passes to qjs_rt_deopt_resume. */
#define QJS_DEOPT_F_FAST_ABI      (1u << 0)
#define QJS_DEOPT_F_GOSUB         (1u << 1)
#define QJS_DEOPT_F_CATCH_HANDLER (1u << 2)
#define QJS_DEOPT_F_DISPATCHER    (1u << 3)
#define QJS_DEOPT_F_MAPPED_ARGS   (1u << 4)
#define QJS_DEOPT_F_GOTO          (1u << 5)

/* QJSDeoptStress.flags: test knobs. */
#define QJS_DEOPT_KNOB_ENTRY_INTERRUPT (1u << 0) /* next resume polls an interrupt at entry */

/*
 * Deopt stress state, one per qjs.wasm instance (that is, per runtime). The
 * host finds it with QJS_DeoptStressState and reads and writes it in linear
 * memory: it sets the seed and rate, and tests read the counters.
 */
typedef struct QJSDeoptStress {
    uint64_t prng;      /* xorshift64 state; 0 = random firing off */
    uint64_t threshold; /* fire when the PRNG's high 32 bits are below it (1 << 32 = always) */
    uint64_t fire_at;   /* if non-zero, also fire at exactly this check */
    uint32_t flags;     /* QJS_DEOPT_KNOB_* */
    uint32_t depth;     /* resumed calls in progress */
    uint64_t stats[QJS_DEOPT_STAT_COUNT];
} QJSDeoptStress;

static QJSDeoptStress qjs_deopt_stress;

QJS_AOT_EXPORT uint32_t QJS_DeoptStressState(void)
{
    return (uint32_t)(uintptr_t)&qjs_deopt_stress;
}

/* Reports whether the stress check at a compiled instruction boundary fires
 * (pc is the instruction's bytecode offset, for debugging). */
QJS_AOT_EXPORT int32_t qjs_rt_deopt_stress_check(JSContext *ctx, int32_t pc)
{
    QJSDeoptStress *st = &qjs_deopt_stress;
    uint64_t n;

    (void)ctx;
    (void)pc;
    n = ++st->stats[QJS_DEOPT_STAT_CHECKS];
    if (st->fire_at != 0 && n == st->fire_at)
        return 1;
    if (st->prng != 0) {
        uint64_t x = st->prng;
        x ^= x << 13;
        x ^= x >> 7;
        x ^= x << 17;
        st->prng = x;
        return (x >> 32) < st->threshold;
    }
    return 0;
}

static int qjs_deopt_force_interrupt(JSContext *ctx, void *opaque)
{
    (void)ctx;
    (void)opaque;
    return 1;
}

/* Converts the compiled frame's captured variable var_ref_idx into the
 * interpreter's representation. Compiled code keeps a captured variable in
 * a detached, GC-listed JSVarRef that its frame owns (aot_sf->var_refs[idx]).
 * The interpreter keeps the value in the frame (*pvalue) and refers to it
 * from sf->var_refs[idx], a weak pointer to an attached var_ref that only the
 * closures own. Returns true if the var_ref is shared with a closure. */
static bool qjs_deopt_attach_var_ref(JSRuntime *rt, JSStackFrame *aot_sf,
                                     JSStackFrame *sf, int idx, JSValue *pvalue)
{
    JSVarRef *vr = aot_sf->var_refs[idx];

    if (!vr)
        return false;
    aot_sf->var_refs[idx] = NULL;
    /* The compiled code left a non-refcounted placeholder in the slot. The
       value goes first: it shares a union with var_ref_idx/stack_frame. */
    JS_FreeValueRT(rt, *pvalue);
    *pvalue = vr->value;
    vr->value = JS_UNDEFINED;
    remove_gc_object(&vr->header);
    if (JS_REF_COUNT(vr) == 1) {
        /* Only the compiled frame referred to it. */
        js_free_rt(rt, vr);
        return false;
    }
    /* Closures share it: attach it to the interpreter frame, which does not
       own it, so drop the compiled frame's reference. */
    JS_REF_COUNT_DEC(vr);
    vr->is_detached = false;
    vr->is_coro = false;
    vr->pvalue = pvalue;
    vr->var_ref_idx = idx;
    vr->stack_frame = sf;
    sf->var_refs[idx] = vr;
    return true;
}

/*
 * Resumes func_obj's call in the interpreter at the instruction that starts
 * at bytecode offset pc.
 *
 * buf holds b->arg_count arguments, b->var_count variables and nstack
 * operand stack values, all owned and in the interpreter's representation:
 * the operand stack's catch offsets carry their handler's pc and a finally
 * block's return address is the int the interpreter's gosub pushes. The
 * slots of captured variables hold a non-refcounted placeholder: their value
 * is in the var_ref the compiled frame aot_sf owns. Arguments past
 * b->arg_count are read from argv. this_val, new_target, argc and argv are
 * the compiled call's and are borrowed.
 *
 * aot_sf is the compiled function's JSStackFrame if it has one (fast-ABI
 * bodies may not), else NULL. It is unlinked from rt->current_stack_frame for
 * the resumed call, so backtraces show the function once, and relinked
 * before returning so the compiled function's epilogue pops it as usual.
 *
 * The helper consumes every value of buf, on every path.
 */
QJS_AOT_EXPORT JSValue qjs_rt_deopt_resume(JSContext *ctx, JSValueConst func_obj,
                                           JSValueConst this_val,
                                           JSValueConst new_target,
                                           int32_t argc, JSValueConst *argv,
                                           JSValue *buf, uint32_t pc,
                                           uint32_t nstack, JSStackFrame *aot_sf,
                                           uint32_t flags)
{
    JSRuntime *rt = ctx->rt;
    QJSDeoptStress *st = &qjs_deopt_stress;
    JSObject *p = JS_VALUE_GET_OBJ(func_obj);
    JSFunctionBytecode *b = p->u.func.function_bytecode;
    JSAsyncFunctionState s;
    JSStackFrame *sf = &s.frame;
    JSValue *arg_buf, *var_buf, *stack_buf, ret;
    JSStackFrame *top;
    int nargs = b->arg_count, nvars = b->var_count;
    int arg_buf_len = max_int(nargs, argc);
    int i, n;
    size_t alloca_size;
    bool unlinked = false, entered, shared = false, forced = false;
    JSInterruptHandler *saved_handler = NULL;

    st->stats[QJS_DEOPT_STAT_RESUMES]++;
    if (st->depth > 0)
        st->stats[QJS_DEOPT_STAT_NESTED]++;
    if (flags & QJS_DEOPT_F_FAST_ABI)
        st->stats[QJS_DEOPT_STAT_FAST_ABI]++;
    if (flags & QJS_DEOPT_F_GOSUB)
        st->stats[QJS_DEOPT_STAT_GOSUB]++;
    if (flags & QJS_DEOPT_F_CATCH_HANDLER)
        st->stats[QJS_DEOPT_STAT_CATCH_HANDLER]++;
    if (flags & QJS_DEOPT_F_DISPATCHER)
        st->stats[QJS_DEOPT_STAT_DISPATCHER]++;
    if (flags & QJS_DEOPT_F_MAPPED_ARGS)
        st->stats[QJS_DEOPT_STAT_MAPPED_ARGS]++;
    if (flags & QJS_DEOPT_F_GOTO)
        st->stats[QJS_DEOPT_STAT_GOTO]++;
    if (!JS_IsUndefined(new_target))
        st->stats[QJS_DEOPT_STAT_CTOR]++;
    if (argc > nargs)
        st->stats[QJS_DEOPT_STAT_EXTRA_ARGS]++;

    /* The frame layout of async_func_init(): arguments (at least argc),
       variables, operand stack, then the var_refs array. It lives on the C
       stack like JS_CallInternal's own frames. */
    alloca_size = sizeof(JSValue) * max_int(arg_buf_len + nvars + b->stack_size, 1) +
                  sizeof(JSVarRef *) * b->var_ref_count;
    if (js_check_stack_overflow(rt, alloca_size)) {
        st->stats[QJS_DEOPT_STAT_STACK_OVERFLOW]++;
        n = nargs + nvars + (int)nstack;
        for (i = 0; i < n; i++)
            JS_FreeValue(ctx, buf[i]);
        return JS_ThrowStackOverflow(ctx);
    }
    arg_buf = alloca(alloca_size);
    var_buf = arg_buf + arg_buf_len;
    stack_buf = var_buf + nvars;

    for (i = 0; i < nargs; i++)
        arg_buf[i] = buf[i];
    for (; i < arg_buf_len; i++)
        arg_buf[i] = js_dup(argv[i]);
    for (i = 0; i < nvars; i++)
        var_buf[i] = buf[nargs + i];
    for (i = 0; i < (int)nstack; i++)
        stack_buf[i] = buf[nargs + nvars + i];

    sf->prev_frame = NULL;
    sf->cur_func = js_dup(func_obj);
    sf->arg_buf = arg_buf;
    sf->var_buf = var_buf;
    sf->var_refs = (JSVarRef **)(stack_buf + b->stack_size);
    sf->var_ref_count = b->var_ref_count;
    sf->arg_count = arg_buf_len;
    sf->is_strict_mode = b->is_strict_mode;
    sf->is_constructor = !JS_IsUndefined(new_target);
    sf->cur_gc_obj = NULL;
    sf->cur_pc = b->byte_code_buf + pc;
    sf->cur_sp = stack_buf + nstack;
    for (i = 0; i < b->var_ref_count; i++)
        sf->var_refs[i] = NULL;
    s.this_val = JS_UNDEFINED; /* JS_CallInternal reads its this_obj argument */
    s.argc = argc;
    s.throw_flag = false;

    if (b->var_ref_count > 0 && b->vardefs) {
        st->stats[QJS_DEOPT_STAT_VARREFS]++;
        for (i = 0; i < nargs + nvars; i++) {
            JSVarDef *vd = &b->vardefs[i];
            JSValue *pv = i < nargs ? &arg_buf[i] : &var_buf[i - nargs];
            if (vd->is_captured && aot_sf &&
                qjs_deopt_attach_var_ref(rt, aot_sf, sf, vd->var_ref_idx, pv))
                shared = true;
        }
        if (shared)
            st->stats[QJS_DEOPT_STAT_VARREF_SHARED]++;
    }

    if (b->is_derived_class_constructor && b->vardefs) {
        for (i = 0; i < nvars; i++) {
            if (b->vardefs[nargs + i].var_name == JS_ATOM_this) {
                if (JS_IsUninitialized(var_buf[i]))
                    st->stats[QJS_DEOPT_STAT_CTOR_BEFORE_SUPER]++;
                else
                    st->stats[QJS_DEOPT_STAT_CTOR_AFTER_SUPER]++;
                break;
            }
        }
    }
    {
        bool for_of = false, for_in = false, in_try = false;
        for (i = 0; i < (int)nstack; i++) {
            JSValue v = stack_buf[i];
            if (JS_VALUE_GET_TAG(v) == JS_TAG_CATCH_OFFSET) {
                if (JS_VALUE_GET_INT(v) == 0)
                    for_of = true;
                else
                    in_try = true;
            } else if (JS_VALUE_GET_TAG(v) == JS_TAG_OBJECT &&
                       JS_VALUE_GET_OBJ(v)->class_id == JS_CLASS_FOR_IN_ITERATOR) {
                for_in = true;
            }
        }
        if (for_of)
            st->stats[QJS_DEOPT_STAT_FOR_OF]++;
        if (for_in)
            st->stats[QJS_DEOPT_STAT_FOR_IN]++;
        if (in_try)
            st->stats[QJS_DEOPT_STAT_TRY]++;
    }

    top = rt->current_stack_frame;
    if (aot_sf && top == aot_sf) {
        rt->current_stack_frame = aot_sf->prev_frame;
        unlinked = true;
        st->stats[QJS_DEOPT_STAT_UNLINKED]++;
    }

    if (st->flags & QJS_DEOPT_KNOB_ENTRY_INTERRUPT) {
        /* Test knob: make the poll at JS_CallInternal's entry fire. */
        st->flags &= ~QJS_DEOPT_KNOB_ENTRY_INTERRUPT;
        forced = true;
        saved_handler = rt->interrupt_handler;
        rt->interrupt_handler = qjs_deopt_force_interrupt;
        ctx->interrupt_counter = 1;
    }

    st->depth++;
    ret = JS_CallInternal(ctx, JS_MKPTR(JS_TAG_INT, &s), this_val, new_target,
                          argc, argv, JS_CALL_FLAG_GENERATOR);
    st->depth--;

    if (forced)
        rt->interrupt_handler = saved_handler;

    /* The generator path clears cur_sp when it enters the frame. It polls
       interrupts first and returns JS_EXCEPTION without touching the frame
       if one is pending: then the frame is still ours to release, like
       async_func_free() would. */
    entered = sf->cur_sp == NULL;
    if (!entered) {
        JSValue *sp;
        st->stats[QJS_DEOPT_STAT_ENTRY_INTERRUPT]++;
        close_var_refs(rt, sf);
        for (sp = sf->arg_buf; sp < sf->cur_sp; sp++)
            JS_FreeValue(ctx, *sp);
    } else if (JS_IsException(ret)) {
        st->stats[QJS_DEOPT_STAT_EXCEPTION]++;
    }

    if (unlinked)
        rt->current_stack_frame = aot_sf;
    JS_FreeValue(ctx, sf->cur_func);
    return ret;
}
