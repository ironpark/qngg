/*
 * Mid-function deopt: resume a compiled function's call in the bytecode
 * interpreter at an instruction boundary.
 *
 * Compiled code spills its frame state (arguments, variables and operand
 * stack, in the interpreter's representation) into a buffer and calls
 * qjs_rt_deopt_resume, which hands the state to the interpreter in one of two
 * ways:
 *
 *   - Direct. When the compiled activation was entered by qjs_aot_dispatch
 *     (that is, by JS_CallInternal's AOT hook), the helper moves the state
 *     into qjs_deopt_pending and returns QJS_AOT_DEOPT_SENTINEL. The compiled
 *     function returns it unchanged, qjs_aot_dispatch pops its frame and
 *     returns it, and the JS_CallInternal that called dispatch builds its own
 *     interpreter frame from the pending state (qjs_aot_deopt_enter) and runs
 *     the rest of the call in its own loop. The compiled activation, its
 *     spill buffer, dispatch's frame and the helper are all gone by then, so
 *     a resumed call costs one interpreter frame of C stack.
 *
 *   - Nested. Otherwise (the activation was entered by a direct AOT -> AOT
 *     call, which bypasses JS_CallInternal; a fast-ABI body; a test knob), it
 *     rebuilds a frame with the layout async_func_init() gives generators and
 *     resumes JS_CallInternal at the instruction through its generator path
 *     (JS_CALL_FLAG_GENERATOR), nested under the compiled activation. The
 *     call's result (or JS_EXCEPTION) becomes the compiled function's result.
 *
 * The baseline compiler's deopt stress mode (QNGG_AOT_DEOPT_STRESS) and MIR
 * code (docs/mir-plan.md §6) call these helpers.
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
    QJS_DEOPT_STAT_EXCEPTION,        /* the resumed call ended with an exception (nested) */
    QJS_DEOPT_STAT_NESTED,           /* a resumed call called compiled code that deopted */
    QJS_DEOPT_STAT_FAST_ABI,         /* from a fast-ABI body */
    QJS_DEOPT_STAT_UNLINKED,         /* the compiled frame was unlinked (nested) */
    QJS_DEOPT_STAT_DISPATCHER,       /* from a dispatcher-mode (irreducible) body */
    QJS_DEOPT_STAT_CTOR,             /* constructor call (new_target defined) */
    QJS_DEOPT_STAT_MAPPED_ARGS,      /* function builds a mapped arguments object */
    QJS_DEOPT_STAT_GOTO,             /* at a goto, resumed at its target */
    QJS_DEOPT_STAT_EXTRA_ARGS,       /* argc > arg_count */
    QJS_DEOPT_STAT_STACK_OVERFLOW,   /* stack overflow before entering */
    QJS_DEOPT_STAT_DIRECT,           /* resumed by the calling JS_CallInternal */
    QJS_DEOPT_STAT_ENTRY_STATE,      /* at function entry: captured values in the buffer */
    QJS_DEOPT_STAT_INLINED,          /* in an inlined body (MIR O2): inlined frames resumed */
    QJS_DEOPT_STAT_INLINED_NESTED,   /* ... two or more of them */
    QJS_DEOPT_STAT_VIRTUAL,          /* virtual objects materialized (MIR O2, aot_rt_escape.c) */
    QJS_DEOPT_STAT_VIRTUAL_OBJECTS,  /* ... the objects */
    QJS_DEOPT_STAT_COUNT,
};

/* Site flags compiled code passes to qjs_rt_deopt_resume. */
#define QJS_DEOPT_F_FAST_ABI      (1u << 0)
#define QJS_DEOPT_F_GOSUB         (1u << 1)
#define QJS_DEOPT_F_CATCH_HANDLER (1u << 2)
#define QJS_DEOPT_F_DISPATCHER    (1u << 3)
#define QJS_DEOPT_F_MAPPED_ARGS   (1u << 4)
#define QJS_DEOPT_F_GOTO          (1u << 5)
#define QJS_DEOPT_F_MIR           (1u << 6) /* from MIR code: also counted in mir_stats */
/* The buffer holds the values of captured arguments and variables whose
   var_ref does not exist yet (a state at function entry; MIR writes every
   slot, undefined where the value is in a var_ref). Without it the slots of
   captured variables are not written (baseline). */
#define QJS_DEOPT_F_CAPTURED      (1u << 7)
/* The buffer is packed (MIR, see qjs_deopt_unpack): unwritten slots, a
   list of the slots it borrows and the references to free after the
   slots. */
#define QJS_DEOPT_F_PACKED        (1u << 8)
/* The buffer holds the frames of inlined calls after the function's own
   (MIR O2, see qjs_deopt_resume_inlined); bits 16..23 of the flags count
   them. */
#define QJS_DEOPT_F_INLINED       (1u << 9)
/* The buffer has a virtual section after its free list: objects to
   materialize (MIR O2, see qjs_deopt_materialize in aot_rt_escape.c). */
#define QJS_DEOPT_F_VIRTUAL       (1u << 10)
#define QJS_DEOPT_DEPTH_SHIFT     16
#define QJS_DEOPT_MAX_INLINED     8

/* QJSDeoptStress.flags: test knobs. */
#define QJS_DEOPT_KNOB_ENTRY_INTERRUPT (1u << 0) /* next resume polls an interrupt at entry (nested) */
#define QJS_DEOPT_KNOB_NESTED          (1u << 1) /* always resume nested */
/* Mutations of virtual object materialization (tests that must fail). */
#define QJS_DEOPT_KNOB_VIRT_NODUP      (1u << 2) /* take the fields' references without dups */
#define QJS_DEOPT_KNOB_VIRT_REORDER    (1u << 3) /* pair the fields' atoms and values in reverse */

/* What compiled code returns, through qjs_aot_dispatch, to the
   JS_CallInternal that called it when it deopted with its state in
   qjs_deopt_pending. Catch offsets never leave a frame, so no call returns
   this value otherwise; its tag is not JS_TAG_UNINITIALIZED, which declines a
   call. */
#define QJS_AOT_DEOPT_SENTINEL JS_MKVAL(JS_TAG_CATCH_OFFSET, -1)

static inline bool qjs_aot_is_deopt(JSValueConst v)
{
    return JS_VALUE_GET_TAG(v) == JS_TAG_CATCH_OFFSET;
}

/* Per-site deopt counts: for each bytecode function that deopted, the
   number of resumes at each pc (an instruction start, the same for every
   finally copy of the instruction). The host reads them in linear memory
   (aot.DeoptSiteCounts): entries of the table with b > 1, each pointing to n
   QJSDeoptSiteCount sorted by pc. A function's entry goes when the bytecode
   is freed. The table uses the C allocator, not the runtime's, so it does not
   show in the runtime's memory usage. */
typedef struct QJSDeoptSiteCount {
    uint32_t pc;
    uint32_t count;
} QJSDeoptSiteCount;

typedef struct QJSDeoptSiteFunc {
    JSFunctionBytecode *b; /* NULL: empty; (void *)1: deleted */
    uint32_t n, cap;
    QJSDeoptSiteCount *sites;
} QJSDeoptSiteFunc;

#define QJS_DEOPT_SITE_DELETED ((JSFunctionBytecode *)1)

/*
 * Deopt state, one per qjs.wasm instance (that is, per runtime). The host
 * finds it with QJS_DeoptStressState and reads and writes it in linear
 * memory: it sets the stress mode's seed and rate, and reads the counters and
 * the per-site counts.
 */
typedef struct QJSDeoptStress {
    uint64_t prng;      /* xorshift64 state; 0 = random firing off */
    uint64_t threshold; /* fire when the PRNG's high 32 bits are below it (1 << 32 = always) */
    uint64_t fire_at;   /* if non-zero, also fire at exactly this check */
    uint32_t flags;     /* QJS_DEOPT_KNOB_* */
    uint32_t depth;     /* nested resumed calls in progress */
    uint64_t stats[QJS_DEOPT_STAT_COUNT];
    uint64_t mir_stats[QJS_DEOPT_STAT_COUNT]; /* the same, for QJS_DEOPT_F_MIR sites */
    QJSDeoptSiteFunc *sites; /* open addressing by b, sites_cap entries (a power of 2) */
    uint32_t sites_cap;
    uint32_t sites_used;     /* entries with b != NULL, deleted ones included */
} QJSDeoptStress;

static QJSDeoptStress qjs_deopt_stress;

/* The state a direct deopt hands to the calling JS_CallInternal. buf and
   var_refs are C-allocated and reused. */
typedef struct QJSDeoptPending {
    bool active;
    JSFunctionBytecode *b;
    uint32_t pc, nstack, flags;
    JSValue *buf; /* arg_count args, var_count vars, nstack operand stack values */
    uint32_t buf_cap;
    JSVarRef **var_refs; /* the compiled frame's var_refs, moved */
    uint32_t var_ref_count, var_refs_cap;
} QJSDeoptPending;

static QJSDeoptPending qjs_deopt_pending;

QJS_AOT_EXPORT uint32_t QJS_DeoptStressState(void)
{
    return (uint32_t)(uintptr_t)&qjs_deopt_stress;
}

static inline void qjs_deopt_count(QJSDeoptStress *st, uint32_t flags, int stat)
{
    st->stats[stat]++;
    if (flags & QJS_DEOPT_F_MIR)
        st->mir_stats[stat]++;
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

static inline uint32_t qjs_deopt_site_hash(const JSFunctionBytecode *b, uint32_t cap)
{
    uint32_t h = (uint32_t)(uintptr_t)b * 0x9E3779B1u;

    return (h ^ (h >> 16)) & (cap - 1);
}

/* Returns b's entry, adding it if add is set (NULL if absent or out of
   memory). */
static QJSDeoptSiteFunc *qjs_deopt_site_func(QJSDeoptStress *st, JSFunctionBytecode *b, bool add)
{
    QJSDeoptSiteFunc *tomb = NULL, *e;
    uint32_t i, cap = st->sites_cap;

    if (cap != 0) {
        for (i = qjs_deopt_site_hash(b, cap);; i = (i + 1) & (cap - 1)) {
            e = &st->sites[i];
            if (e->b == b)
                return e;
            if (e->b == NULL)
                break;
            if (e->b == QJS_DEOPT_SITE_DELETED && !tomb)
                tomb = e;
        }
        if (!add)
            return NULL;
        if (tomb) {
            tomb->b = b;
            return tomb;
        }
    }
    if (!add)
        return NULL;
    if ((st->sites_used + 1) * 2 > cap) {
        /* Grow (or rehash away the deleted entries). */
        uint32_t ncap = cap ? cap : 64, live = 0;
        QJSDeoptSiteFunc *old = st->sites, *tab;
        for (i = 0; i < cap; i++)
            if (old[i].b != NULL && old[i].b != QJS_DEOPT_SITE_DELETED)
                live++;
        while ((live + 1) * 4 > ncap)
            ncap *= 2;
        tab = calloc(ncap, sizeof(*tab));
        if (!tab)
            return NULL;
        for (i = 0; i < cap; i++) {
            uint32_t k;
            if (old[i].b == NULL || old[i].b == QJS_DEOPT_SITE_DELETED)
                continue;
            for (k = qjs_deopt_site_hash(old[i].b, ncap); tab[k].b != NULL; k = (k + 1) & (ncap - 1))
                ;
            tab[k] = old[i];
        }
        free(old);
        st->sites = tab;
        st->sites_cap = ncap;
        st->sites_used = live;
        cap = ncap;
    }
    for (i = qjs_deopt_site_hash(b, cap); st->sites[i].b != NULL; i = (i + 1) & (cap - 1))
        ;
    e = &st->sites[i];
    e->b = b;
    e->n = e->cap = 0;
    e->sites = NULL;
    st->sites_used++;
    return e;
}

/* Counts a deopt of b at pc. */
static void qjs_deopt_count_site(QJSDeoptStress *st, JSFunctionBytecode *b, uint32_t pc)
{
    QJSDeoptSiteFunc *e = qjs_deopt_site_func(st, b, true);
    uint32_t lo = 0, hi;

    if (!e)
        return;
    hi = e->n;
    while (lo < hi) {
        uint32_t mid = (lo + hi) / 2;
        if (e->sites[mid].pc < pc)
            lo = mid + 1;
        else
            hi = mid;
    }
    if (lo < e->n && e->sites[lo].pc == pc) {
        if (e->sites[lo].count != UINT32_MAX)
            e->sites[lo].count++;
        return;
    }
    if (e->n == e->cap) {
        uint32_t ncap = e->cap ? e->cap * 2 : 4;
        QJSDeoptSiteCount *s = realloc(e->sites, ncap * sizeof(*s));
        if (!s)
            return;
        e->sites = s;
        e->cap = ncap;
    }
    memmove(&e->sites[lo + 1], &e->sites[lo], (e->n - lo) * sizeof(e->sites[0]));
    e->sites[lo].pc = pc;
    e->sites[lo].count = 1;
    e->n++;
}

/* Drops b's per-site counts (free_function_bytecode). */
static void qjs_deopt_sites_forget(JSFunctionBytecode *b)
{
    QJSDeoptStress *st = &qjs_deopt_stress;
    QJSDeoptSiteFunc *e;

    if (likely(st->sites_used == 0))
        return;
    e = qjs_deopt_site_func(st, b, false);
    if (!e)
        return;
    free(e->sites);
    e->sites = NULL;
    e->n = e->cap = 0;
    e->b = QJS_DEOPT_SITE_DELETED;
}

static int qjs_deopt_force_interrupt(JSContext *ctx, void *opaque)
{
    (void)ctx;
    (void)opaque;
    return 1;
}

/* Converts the compiled frame's captured variable var_ref_idx into the
 * interpreter's representation. Compiled code keeps a captured variable in
 * a detached, GC-listed JSVarRef that its frame owns (src[idx], moved out:
 * the slot is NULLed). The interpreter keeps the value in the frame
 * (*pvalue) and refers to it from sf->var_refs[idx], a weak pointer to an
 * attached var_ref that only the closures own. Returns true if the var_ref
 * is shared with a closure. Without a var_ref, *pvalue stays as it is. */
static bool qjs_deopt_attach_var_ref(JSRuntime *rt, JSVarRef **src,
                                     JSStackFrame *sf, int idx, JSValue *pvalue)
{
    JSVarRef *vr = src[idx];

    if (!vr)
        return false;
    src[idx] = NULL;
    /* The value goes first: it shares a union with var_ref_idx and
       stack_frame. The slot held no reference (undefined, or a value the
       caller released). */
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

/* Releases the values of a spilled state that was never handed over: every
 * slot but the captured ones the compiled code did not write. */
static void qjs_deopt_free_buf(JSContext *ctx, JSFunctionBytecode *b,
                               JSValue *buf, uint32_t nstack, uint32_t flags)
{
    int i, nargs = b->arg_count, nvars = b->var_count;

    for (i = 0; i < nargs + nvars + (int)nstack; i++) {
        if (i < nargs + nvars && !(flags & QJS_DEOPT_F_CAPTURED) &&
            b->vardefs && b->vardefs[i].is_captured)
            continue;
        JS_FreeValue(ctx, buf[i]);
    }
}

/*
 * Fills an interpreter frame of b from a spilled state and counts the
 * resume. sf has its arg_buf (arg_buf_len >= arg_count values; the ones
 * past arg_count are dup'd from argv), var_buf, var_refs (all NULL) and
 * var_ref_count set up. The captured variables come from src_vr, the
 * compiled frame's var_refs, which are moved (NULLed). Returns the top of
 * the operand stack.
 */
static JSValue *qjs_deopt_fill(JSContext *ctx, JSFunctionBytecode *b, JSStackFrame *sf,
                               int arg_buf_len, int argc, JSValueConst *argv,
                               JSValueConst new_target, JSValue *buf,
                               uint32_t nstack, JSVarRef **src_vr, uint32_t flags)
{
    JSRuntime *rt = ctx->rt;
    QJSDeoptStress *st = &qjs_deopt_stress;
    JSValue *arg_buf = sf->arg_buf, *var_buf = sf->var_buf;
    JSValue *stack_buf = var_buf + b->var_count;
    int nargs = b->arg_count, nvars = b->var_count;
    int i;
    bool shared = false, entry = false;

    qjs_deopt_count(st, flags, QJS_DEOPT_STAT_RESUMES);
    if (st->depth > 0)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_NESTED);
    if (flags & QJS_DEOPT_F_FAST_ABI)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_FAST_ABI);
    if (flags & QJS_DEOPT_F_GOSUB)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_GOSUB);
    if (flags & QJS_DEOPT_F_CATCH_HANDLER)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_CATCH_HANDLER);
    if (flags & QJS_DEOPT_F_DISPATCHER)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_DISPATCHER);
    if (flags & QJS_DEOPT_F_MAPPED_ARGS)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_MAPPED_ARGS);
    if (flags & QJS_DEOPT_F_GOTO)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_GOTO);
    if (!JS_IsUndefined(new_target))
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_CTOR);
    if (argc > nargs)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_EXTRA_ARGS);

    for (i = 0; i < nargs; i++)
        arg_buf[i] = buf[i];
    for (; i < arg_buf_len; i++)
        arg_buf[i] = js_dup(argv[i]);
    for (i = 0; i < nvars; i++)
        var_buf[i] = buf[nargs + i];
    for (i = 0; i < (int)nstack; i++)
        stack_buf[i] = buf[nargs + nvars + i];

    if (b->var_ref_count > 0 && b->vardefs) {
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_VARREFS);
        for (i = 0; i < nargs + nvars; i++) {
            JSVarDef *vd = &b->vardefs[i];
            JSValue *pv = i < nargs ? &arg_buf[i] : &var_buf[i - nargs];
            if (!vd->is_captured)
                continue;
            if (!(flags & QJS_DEOPT_F_CAPTURED)) {
                *pv = JS_UNDEFINED; /* not written */
            } else if (src_vr && src_vr[vd->var_ref_idx]) {
                JS_FreeValue(ctx, *pv);
                *pv = JS_UNDEFINED;
            } else {
                entry = true; /* the var_ref does not exist yet */
            }
            if (src_vr && qjs_deopt_attach_var_ref(rt, src_vr, sf, vd->var_ref_idx, pv))
                shared = true;
        }
        if (shared)
            qjs_deopt_count(st, flags, QJS_DEOPT_STAT_VARREF_SHARED);
        if (entry)
            qjs_deopt_count(st, flags, QJS_DEOPT_STAT_ENTRY_STATE);
    }

    if (b->is_derived_class_constructor && b->vardefs) {
        for (i = 0; i < nvars; i++) {
            if (b->vardefs[nargs + i].var_name == JS_ATOM_this) {
                if (JS_IsUninitialized(var_buf[i]))
                    qjs_deopt_count(st, flags, QJS_DEOPT_STAT_CTOR_BEFORE_SUPER);
                else
                    qjs_deopt_count(st, flags, QJS_DEOPT_STAT_CTOR_AFTER_SUPER);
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
            qjs_deopt_count(st, flags, QJS_DEOPT_STAT_FOR_OF);
        if (for_in)
            qjs_deopt_count(st, flags, QJS_DEOPT_STAT_FOR_IN);
        if (in_try)
            qjs_deopt_count(st, flags, QJS_DEOPT_STAT_TRY);
    }
    return stack_buf + nstack;
}

/* Resumes the call nested under the compiled activation (see the top of
   this file). */
static JSValue qjs_deopt_resume_nested(JSContext *ctx, JSValueConst func_obj,
                                       JSValueConst this_val,
                                       JSValueConst new_target,
                                       int32_t argc, JSValueConst *argv,
                                       JSValue *buf, uint32_t pc,
                                       uint32_t nstack, JSStackFrame *aot_sf,
                                       uint32_t flags, bool throw_flag)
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
    int i;
    size_t alloca_size;
    bool unlinked = false, entered, forced = false;
    JSInterruptHandler *saved_handler = NULL;

    /* The frame layout of async_func_init(): arguments (at least argc),
       variables, operand stack, then the var_refs array. It lives on the C
       stack like JS_CallInternal's own frames. */
    alloca_size = sizeof(JSValue) * max_int(arg_buf_len + nvars + b->stack_size, 1) +
                  sizeof(JSVarRef *) * b->var_ref_count;
    if (js_check_stack_overflow(rt, alloca_size)) {
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_RESUMES);
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_STACK_OVERFLOW);
        qjs_deopt_free_buf(ctx, b, buf, nstack, flags);
        return JS_ThrowStackOverflow(ctx);
    }
    arg_buf = alloca(alloca_size);
    var_buf = arg_buf + arg_buf_len;
    stack_buf = var_buf + nvars;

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
    for (i = 0; i < b->var_ref_count; i++)
        sf->var_refs[i] = NULL;
    sf->cur_sp = qjs_deopt_fill(ctx, b, sf, arg_buf_len, argc, argv, new_target,
                                buf, nstack, aot_sf ? aot_sf->var_refs : NULL, flags);
    s.this_val = JS_UNDEFINED; /* JS_CallInternal reads its this_obj argument */
    s.argc = argc;
    s.throw_flag = throw_flag;

    top = rt->current_stack_frame;
    if (aot_sf && top == aot_sf) {
        rt->current_stack_frame = aot_sf->prev_frame;
        unlinked = true;
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_UNLINKED);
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
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_ENTRY_INTERRUPT);
        close_var_refs(rt, sf);
        for (sp = sf->arg_buf; sp < sf->cur_sp; sp++)
            JS_FreeValue(ctx, *sp);
    } else if (JS_IsException(ret)) {
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_EXCEPTION);
    }

    if (unlinked)
        rt->current_stack_frame = aot_sf;
    JS_FreeValue(ctx, sf->cur_func);
    return ret;
}

/* Moves a spilled state into qjs_deopt_pending for the JS_CallInternal that
   called qjs_aot_dispatch. Returns false if out of memory. */
static bool qjs_deopt_stash(JSFunctionBytecode *b, JSValue *buf, uint32_t pc,
                            uint32_t nstack, JSStackFrame *aot_sf, uint32_t flags)
{
    QJSDeoptPending *pd = &qjs_deopt_pending;
    uint32_t n = b->arg_count + b->var_count + nstack;
    uint32_t nvr = aot_sf->var_ref_count;
    uint32_t i;

    if (n > pd->buf_cap) {
        JSValue *nb = realloc(pd->buf, sizeof(JSValue) * n);
        if (!nb)
            return false;
        pd->buf = nb;
        pd->buf_cap = n;
    }
    if (nvr > pd->var_refs_cap) {
        JSVarRef **nv = realloc(pd->var_refs, sizeof(JSVarRef *) * nvr);
        if (!nv)
            return false;
        pd->var_refs = nv;
        pd->var_refs_cap = nvr;
    }
    memcpy(pd->buf, buf, sizeof(JSValue) * n);
    for (i = 0; i < nvr; i++) {
        pd->var_refs[i] = aot_sf->var_refs[i];
        aot_sf->var_refs[i] = NULL;
    }
    pd->active = true;
    pd->b = b;
    pd->pc = pc;
    pd->nstack = nstack;
    pd->flags = flags;
    pd->var_ref_count = nvr;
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
 * slots of captured variables hold undefined or are not written (see
 * QJS_DEOPT_F_CAPTURED): their value is in the var_ref the compiled frame
 * aot_sf owns. Arguments past b->arg_count are read from argv. this_val,
 * new_target, argc and argv are the compiled call's and are borrowed.
 *
 * aot_sf is the compiled function's JSStackFrame if it has one (fast-ABI
 * bodies may not), else NULL.
 *
 * If aot_sf is the frame qjs_aot_dispatch made for this call, the state
 * moves to qjs_deopt_pending and the result is QJS_AOT_DEOPT_SENTINEL, which
 * the compiled function must return as it is (its frees are done; the
 * buffer can go). Otherwise the call resumes nested: aot_sf is unlinked from
 * rt->current_stack_frame for the resumed call, so backtraces show the
 * function once, and relinked before returning so the compiled function's
 * epilogue pops it as usual.
 *
 * The helper consumes every value of buf, on every path.
 */
/*
 * Unpacks a QJS_DEOPT_F_PACKED buffer of n slots into the form the rest of
 * the helper takes (every slot written, the buffer owning each value). MIR
 * code packs its spill so that a guard's exit is straight-line stores
 * (aot/internal/mir/codegen/deopt.go):
 *
 *   - Slots it does not write (dead, or the value is in a var_ref) hold
 *     all-one bits: the code fills the slots with 0xff bytes first. No
 *     JSValue has that bit pattern (an object at address 0xffffffff). They
 *     become undefined.
 *   - buf[n] is a header: the low 32 bits count the slots the buffer only
 *     borrows (nd), the high 32 bits the references to free (nf).
 *   - buf[n + 1 .. n + nd] are the indexes of the borrowed slots, which
 *     are dup'd here.
 *   - buf[n + 1 + nd .. n + nd + nf] are references the activation held
 *     that no slot takes, freed here after the dups.
 *   - with QJS_DEOPT_F_VIRTUAL, a virtual section follows: objects
 *     scalar-replaced by MIR O2, materialized after the dups and before the
 *     frees into the slots that hold them (qjs_deopt_materialize).
 *
 * Returns false, every slot released and an exception pending, when
 * materializing ran out of memory.
 */
static bool qjs_deopt_materialize(JSContext *ctx, JSValue *slots, uint32_t n,
                                  const uint64_t *vs, uint32_t knobs);

static bool qjs_deopt_unpack(JSContext *ctx, JSValue *buf, uint32_t n, uint32_t flags)
{
    uint64_t hdr, all_ones = ~(uint64_t)0;
    uint32_t i, nd, nf;
    bool ok = true;

    for (i = 0; i < n; i++) {
        if (memcmp(&buf[i], &all_ones, sizeof(all_ones)) == 0)
            buf[i] = JS_UNDEFINED;
    }
    memcpy(&hdr, &buf[n], sizeof(hdr));
    nd = (uint32_t)hdr;
    nf = (uint32_t)(hdr >> 32);
    for (i = 0; i < nd; i++) {
        uint64_t k;
        memcpy(&k, &buf[n + 1 + i], sizeof(k));
        assert(k < n);
        buf[k] = js_dup(buf[k]);
    }
    if (flags & QJS_DEOPT_F_VIRTUAL)
        ok = qjs_deopt_materialize(ctx, buf, n, (const uint64_t *)&buf[n + 1 + nd + nf],
                                   qjs_deopt_stress.flags);
    for (i = 0; i < nf; i++)
        JS_FreeValue(ctx, buf[n + 1 + nd + i]);
    if (!ok) {
        /* Out of memory materializing: the call throws. */
        for (i = 0; i < n; i++)
            JS_FreeValue(ctx, buf[i]);
    }
    return ok;
}

static JSValue qjs_deopt_resume_frame(JSContext *ctx, JSValueConst func_obj,
                                      JSValueConst this_val,
                                      JSValueConst new_target,
                                      int32_t argc, JSValueConst *argv,
                                      JSValue *buf, uint32_t pc,
                                      uint32_t nstack, JSStackFrame *aot_sf,
                                      uint32_t flags);
static JSValue qjs_deopt_resume_inlined(JSContext *ctx, JSValueConst func_obj,
                                        JSValueConst this_val,
                                        JSValueConst new_target,
                                        int32_t argc, JSValueConst *argv,
                                        JSValue *buf, uint32_t pc,
                                        uint32_t nstack, JSStackFrame *aot_sf,
                                        uint32_t flags);

QJS_AOT_EXPORT JSValue qjs_rt_deopt_resume(JSContext *ctx, JSValueConst func_obj,
                                           JSValueConst this_val,
                                           JSValueConst new_target,
                                           int32_t argc, JSValueConst *argv,
                                           JSValue *buf, uint32_t pc,
                                           uint32_t nstack, JSStackFrame *aot_sf,
                                           uint32_t flags)
{
    QJSDeoptStress *st = &qjs_deopt_stress;
    JSFunctionBytecode *b = JS_VALUE_GET_OBJ(func_obj)->u.func.function_bytecode;

    if (flags & QJS_DEOPT_F_INLINED)
        return qjs_deopt_resume_inlined(ctx, func_obj, this_val, new_target, argc, argv,
                                        buf, pc, nstack, aot_sf, flags);
    if ((flags & QJS_DEOPT_F_PACKED) &&
        !qjs_deopt_unpack(ctx, buf, b->arg_count + b->var_count + nstack, flags))
        return JS_EXCEPTION;
    qjs_deopt_count_site(st, b, pc);
    return qjs_deopt_resume_frame(ctx, func_obj, this_val, new_target, argc, argv,
                                  buf, pc, nstack, aot_sf, flags);
}

/* Resumes the compiled function's own frame (an unpacked buffer, the site
   counted): directly or nested. */
static JSValue qjs_deopt_resume_frame(JSContext *ctx, JSValueConst func_obj,
                                      JSValueConst this_val,
                                      JSValueConst new_target,
                                      int32_t argc, JSValueConst *argv,
                                      JSValue *buf, uint32_t pc,
                                      uint32_t nstack, JSStackFrame *aot_sf,
                                      uint32_t flags)
{
    JSRuntime *rt = ctx->rt;
    QJSDeoptStress *st = &qjs_deopt_stress;
    JSFunctionBytecode *b = JS_VALUE_GET_OBJ(func_obj)->u.func.function_bytecode;

    if (aot_sf && aot_sf == qjs_aot_dispatch_frame && rt->current_stack_frame == aot_sf &&
        !(flags & QJS_DEOPT_F_FAST_ABI) &&
        !(st->flags & (QJS_DEOPT_KNOB_NESTED | QJS_DEOPT_KNOB_ENTRY_INTERRUPT)) &&
        !qjs_deopt_pending.active &&
        qjs_deopt_stash(b, buf, pc, nstack, aot_sf, flags))
        return QJS_AOT_DEOPT_SENTINEL;
    return qjs_deopt_resume_nested(ctx, func_obj, this_val, new_target, argc, argv,
                                   buf, pc, nstack, aot_sf, flags, false);
}

/*
 * JS_CallInternal's side of a direct deopt: b's compiled code returned
 * QJS_AOT_DEOPT_SENTINEL, and JS_CallInternal set up its own frame sf for
 * the call (arg_buf = local_buf with sf->arg_count = max(arg_count, argc)
 * values, var_buf, var_refs all NULL, linked). This fills it from
 * qjs_deopt_pending, points sf->cur_pc at the resume instruction and returns
 * the top of the operand stack.
 */
static JSValue *qjs_aot_deopt_enter(JSContext *ctx, JSStackFrame *sf, JSFunctionBytecode *b,
                                    int argc, JSValueConst *argv, JSValueConst new_target)
{
    QJSDeoptStress *st = &qjs_deopt_stress;
    QJSDeoptPending *pd = &qjs_deopt_pending;
    JSValue *sp;
    uint32_t i;

    assert(pd->active && pd->b == b);
    pd->active = false;
    qjs_deopt_count(st, pd->flags, QJS_DEOPT_STAT_DIRECT);
    sp = qjs_deopt_fill(ctx, b, sf, sf->arg_count, argc, argv, new_target, pd->buf,
                        pd->nstack, pd->var_refs, pd->flags);
    /* var_refs no captured variable names (none expected) */
    for (i = 0; i < pd->var_ref_count; i++) {
        if (pd->var_refs[i])
            free_var_ref(ctx->rt, pd->var_refs[i]);
    }
    sf->cur_pc = b->byte_code_buf + pd->pc;
    return sp;
}

/* JS_CallInternal could not set up its frame for a direct deopt (stack
   overflow): release the pending state. */
static void qjs_aot_deopt_discard(JSRuntime *rt, JSFunctionBytecode *b)
{
    QJSDeoptStress *st = &qjs_deopt_stress;
    QJSDeoptPending *pd = &qjs_deopt_pending;
    uint32_t i;

    assert(pd->active && pd->b == b);
    pd->active = false;
    qjs_deopt_count(st, pd->flags, QJS_DEOPT_STAT_RESUMES);
    qjs_deopt_count(st, pd->flags, QJS_DEOPT_STAT_STACK_OVERFLOW);
    qjs_deopt_free_buf(b->realm, b, pd->buf, pd->nstack, pd->flags);
    for (i = 0; i < pd->var_ref_count; i++) {
        if (pd->var_refs[i])
            free_var_ref(rt, pd->var_refs[i]);
    }
}

/*
 * Inlined frames (MIR O2, M4b). The compiled function inlined calls, and a
 * guard of an inlined body failed: the buffer holds a frame per call, the
 * compiled function's own first (at the call, its operand stack holding
 * the call's function, this and arguments) and the innermost last:
 *
 *   - buf[0 .. depth - 1]: a word per inlined frame (outermost first), its
 *     resume pc in the low 32 bits, its operand stack depth in the high 32;
 *   - from buf[depth], the slots of every frame (each frame's arguments,
 *     variables and operand stack: b->arg_count + b->var_count + nstack
 *     values), packed as one buffer (QJS_DEOPT_F_PACKED).
 *
 * pc and nstack are the compiled function's: the pc of its call. An
 * inlined frame's function, this and arguments are the operands of its
 * caller's call (OP_call*, OP_call_method), which the frame borrows.
 *
 * The innermost frame resumes nested, the frames of its callers linked for
 * backtraces; each caller then resumes after its call with the result on
 * its operand stack (or with the exception thrown at the call), the
 * compiled function's own frame last, as qjs_rt_deopt_resume would. An
 * inlined caller at a tail call (OP_tail_call*, which MIR inlines as a
 * call and a return) is not resumed: its values are freed and the inner
 * result is its own; so is the compiled function's frame (M4d: MIR O2
 * inlines its tail calls when no closure captures its variables, which
 * nothing then closes), whose result is the inner one. The
 * deopt is counted at the compiled function's call, so that a recompile
 * leaves the call to the interpreter (mir-m0 E6).
 */
typedef struct QJSDeoptFrame {
    JSValue func, this_val; /* borrowed: the caller's operands (frame 0: the call's) */
    JSFunctionBytecode *b;
    JSValue *buf;           /* arg_count arguments, var_count variables, nstack operands */
    JSValueConst *argv;
    int argc;
    uint32_t pc, nstack;
    int call_argc;          /* the call at pc (frames that have an inner one) */
    uint32_t call_size;
    bool method;
    bool tail;              /* the call at pc is a tail call */
} QJSDeoptFrame;

/* Decodes the call instruction at pc of b; false if it is not one. */
static bool qjs_deopt_decode_call(JSFunctionBytecode *b, uint32_t pc, QJSDeoptFrame *f)
{
    const uint8_t *ip = b->byte_code_buf + pc;

    if (pc >= (uint32_t)b->byte_code_len)
        return false;
    f->tail = false;
    switch (*ip) {
    case OP_tail_call:
    case OP_tail_call_method:
        f->tail = true;
        f->call_argc = get_u16(ip + 1);
        f->call_size = 3;
        f->method = *ip == OP_tail_call_method;
        return true;
    case OP_call:
    case OP_call_method:
        f->call_argc = get_u16(ip + 1);
        f->call_size = 3;
        f->method = *ip == OP_call_method;
        return true;
    case OP_call0:
    case OP_call1:
    case OP_call2:
    case OP_call3:
        f->call_argc = *ip - OP_call0;
        f->call_size = 1;
        f->method = false;
        return true;
    default:
        return false;
    }
}

static JSValue qjs_deopt_resume_inlined(JSContext *ctx, JSValueConst func_obj,
                                        JSValueConst this_val,
                                        JSValueConst new_target,
                                        int32_t argc, JSValueConst *argv,
                                        JSValue *buf, uint32_t pc,
                                        uint32_t nstack, JSStackFrame *aot_sf,
                                        uint32_t flags)
{
    JSRuntime *rt = ctx->rt;
    QJSDeoptStress *st = &qjs_deopt_stress;
    QJSDeoptFrame fr[QJS_DEOPT_MAX_INLINED + 1];
    JSStackFrame links[QJS_DEOPT_MAX_INLINED];
    uint32_t depth = (flags >> QJS_DEOPT_DEPTH_SHIFT) & 0xff;
    JSValue *slots = buf + depth, ret = JS_UNDEFINED;
    uint32_t i, n = 0;
    bool throw_flag = false;
    int k;

    flags &= ~(QJS_DEOPT_F_INLINED | (0xffu << QJS_DEOPT_DEPTH_SHIFT));
    assert(depth >= 1 && depth <= QJS_DEOPT_MAX_INLINED && (flags & QJS_DEOPT_F_PACKED));

    /* Lay the frames out. An inlined frame's function is an operand of its
       caller's call, which the code always writes: a valid value before
       unpacking, borrowed or owned. */
    fr[0].func = func_obj;
    fr[0].this_val = this_val;
    fr[0].b = JS_VALUE_GET_OBJ(func_obj)->u.func.function_bytecode;
    fr[0].argv = argv;
    fr[0].argc = argc;
    fr[0].pc = pc;
    fr[0].nstack = nstack;
    for (i = 0;; i++) {
        QJSDeoptFrame *f = &fr[i], *g;
        JSValue *stk;
        uint32_t at;
        uint64_t meta;

        f->buf = slots + n;
        n += f->b->arg_count + f->b->var_count + f->nstack;
        if (i == depth)
            break;
        if (!qjs_deopt_decode_call(f->b, f->pc, f) ||
            f->nstack < (uint32_t)f->call_argc + 1 + f->method) {
            assert(!"deopt: an inlined frame's caller is not at a call");
            abort();
        }
        if (i == 0 && f->tail && aot_sf && aot_sf->var_ref_count != 0) {
            assert(!"deopt: the compiled function is at a tail call with captured variables");
            abort();
        }
        stk = f->buf + f->b->arg_count + f->b->var_count;
        at = f->nstack - f->call_argc;
        g = &fr[i + 1];
        g->func = stk[at - 1];
        g->this_val = f->method ? stk[at - 2] : JS_UNDEFINED;
        g->argv = stk + at;
        g->argc = f->call_argc;
        if (JS_VALUE_GET_TAG(g->func) != JS_TAG_OBJECT ||
            !js_class_has_bytecode(JS_VALUE_GET_OBJ(g->func)->class_id)) {
            assert(!"deopt: an inlined frame's function is not a bytecode function");
            abort();
        }
        g->b = JS_VALUE_GET_OBJ(g->func)->u.func.function_bytecode;
        memcpy(&meta, &buf[i], sizeof(meta));
        g->pc = (uint32_t)meta;
        g->nstack = (uint32_t)(meta >> 32);
    }

    if (!qjs_deopt_unpack(ctx, slots, n, flags))
        return JS_EXCEPTION;
    /* A this materialized from a virtual object is in the slot only now. */
    for (i = 0; i < depth; i++) {
        QJSDeoptFrame *f = &fr[i];
        JSValue *stk = f->buf + f->b->arg_count + f->b->var_count;

        if (f->method)
            fr[i + 1].this_val = stk[f->nstack - f->call_argc - 2];
    }
    qjs_deopt_count_site(st, fr[0].b, fr[0].pc);
    qjs_deopt_count(st, flags, QJS_DEOPT_STAT_INLINED);
    if (depth >= 2)
        qjs_deopt_count(st, flags, QJS_DEOPT_STAT_INLINED_NESTED);
    flags &= ~(QJS_DEOPT_F_PACKED | QJS_DEOPT_F_VIRTUAL);

    /* The callers' frames, for backtraces while the inner ones run: the
       compiled function's frame is linked (at its call), the inlined
       callers get a frame each. */
    if (aot_sf)
        aot_sf->cur_pc = fr[0].b->byte_code_buf + fr[0].pc + 1;
    for (i = 1; i < depth; i++) {
        JSStackFrame *l = &links[i];
        QJSDeoptFrame *f = &fr[i];

        memset(l, 0, sizeof(*l));
        l->prev_frame = rt->current_stack_frame;
        l->cur_func = f->func;
        l->arg_buf = f->buf;
        l->var_buf = f->buf + f->b->arg_count;
        l->arg_count = f->b->arg_count;
        l->is_strict_mode = f->b->is_strict_mode;
        l->cur_pc = f->b->byte_code_buf + f->pc + 1;
        rt->current_stack_frame = l;
    }

    /* Innermost first; each caller resumes after its call. */
    for (k = depth; k >= 0; k--) {
        QJSDeoptFrame *f = &fr[k];

        if (k < (int)depth) {
            JSValue *stk = f->buf + f->b->arg_count + f->b->var_count;
            uint32_t npop = f->call_argc + 1 + f->method, j;

            if (k >= 1)
                rt->current_stack_frame = links[k].prev_frame;
            for (j = f->nstack - npop; j < f->nstack; j++)
                JS_FreeValue(ctx, stk[j]);
            f->nstack -= npop;
            if (f->tail) {
                /* Its tail call's result is its own. */
                uint32_t nb = f->b->arg_count + f->b->var_count + f->nstack;

                for (j = 0; j < nb; j++)
                    JS_FreeValue(ctx, f->buf[j]);
                continue;
            }
            if (JS_IsException(ret)) {
                throw_flag = true;
            } else {
                throw_flag = false;
                stk[f->nstack++] = ret;
            }
            f->pc += f->call_size;
        }
        if (k == 0)
            break;
        ret = qjs_deopt_resume_nested(ctx, f->func, f->this_val, JS_UNDEFINED, f->argc, f->argv,
                                      f->buf, f->pc, f->nstack, NULL, flags, throw_flag);
    }
    if (fr[0].tail)
        return ret;
    if (throw_flag)
        return qjs_deopt_resume_nested(ctx, func_obj, this_val, new_target, argc, argv,
                                       fr[0].buf, fr[0].pc, fr[0].nstack, aot_sf, flags, true);
    return qjs_deopt_resume_frame(ctx, func_obj, this_val, new_target, argc, argv,
                                  fr[0].buf, fr[0].pc, fr[0].nstack, aot_sf, flags);
}
