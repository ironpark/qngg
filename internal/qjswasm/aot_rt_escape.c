/*
 * MIR O2 allocations and virtual objects (docs/mir-plan.md M4d;
 * aot/internal/mir/opt/escape*.go, aot/internal/mir/codegen/alloc_obj.go
 * and deopt_virtual.go). Included by aot_rt.c after aot_rt_ctor.c and
 * aot_rt_deopt.c.
 *
 * O2 compiles a new expression whose constructor only assigns arguments
 * and constants to properties of this (a constructor template) as the
 * allocation of a plain object of that layout: qjs_rt_alloc_obj, behind
 * guards whose epoch cell qjs_rt_ctor_revalidate refreshes. Escape analysis
 * then keeps the objects that do not escape in SSA values; a deopt
 * materializes them (qjs_deopt_materialize) before the interpreter resumes.
 */

/* qjs_rt_ctor_revalidate's cache entry is the one qjs_rt_call_ctor fills. */

/*
 * The allocation of OpAllocObj: a plain object with prototype proto (an
 * address) and the n own C_W_E data properties atoms[i] = vals[i], where
 * buf holds the n values (borrowed: the object takes references of its own)
 * then the n atoms, a word each. Runs no JS and does not throw: on failure
 * (out of memory) it returns JS_UNINITIALIZED, the exception dropped, and
 * the code deopts at the new expression, which fails again in the
 * interpreter and throws.
 */
QJS_AOT_EXPORT JSValue qjs_rt_alloc_obj(JSContext *ctx, uint32_t proto, int32_t n,
                                        const uint64_t *buf)
{
    uint32_t atoms[QJS_CTOR_SHAPE_MAX_PROPS];
    JSValue vals[QJS_CTOR_SHAPE_MAX_PROPS];
    JSValue obj;
    int32_t i;

    if (n < 0 || n > (int32_t)QJS_CTOR_SHAPE_MAX_PROPS || proto == 0)
        return JS_UNINITIALIZED;
    for (i = 0; i < n; i++) {
        JSValue v;
        memcpy(&v, &buf[i], sizeof(v));
        vals[i] = js_dup(v);
        atoms[i] = (uint32_t)buf[n + i];
    }
    obj = qjs_rt_new_shape_obj(ctx, proto, n, atoms, vals);
    if (unlikely(JS_IsException(obj))) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return JS_UNINITIALIZED;
    }
    return obj;
}

/*
 * Revalidates the epoch cell of an OpCtorOK guard (mir.CtorGuard) found
 * stale: fn (a value the code holds, compared equal to the constructor the
 * template was read from, and whose shape and prototype slot the code
 * checked) must still make, by qjs_rt_call_ctor's own analysis, a direct-fill
 * object of nprops properties with prototype proto from the bytecode
 * init_bc (the constructor's, or a delegated constructor's initializer,
 * found on init_holder, with Function.prototype at fn_proto: 0 for a
 * direct constructor): the prototype chain still lets each assignment
 * create its property, and the objects the code then reads at constant
 * addresses are those live ones.
 * Analyzing marks the bytecodes and prototypes as qjs_rt_call_ctor's cache
 * does, so their changes and deaths bump proto_epoch. Returns 1 with
 * cell.epoch = rt->proto_epoch if the template holds; else records the
 * failure in the cell. Runs no JS, allocates nothing, does not throw.
 */
QJS_AOT_EXPORT int32_t qjs_rt_ctor_revalidate(JSContext *ctx, uint32_t cell_addr,
                                              JSValueConst fn, uint32_t proto,
                                              uint32_t init_bc, uint32_t init_holder,
                                              uint32_t fn_proto, uint32_t nprops)
{
    JSRuntime *rt = ctx->rt;
    QJSAOTGConstTable *t = rt->aot_gconst;
    QJSAOTEpochCell *c = (QJSAOTEpochCell *)(uintptr_t)cell_addr;
    uint32_t epoch = rt->proto_epoch;
    QJSCtorCacheEntry e;
    JSObject *p;

    if (unlikely(!t || !c || epoch == 0))
        return 0;
    if (c->fail == epoch) {
        t->reval_skip++;
        return 0;
    }
    if (JS_VALUE_GET_TAG(fn) != JS_TAG_OBJECT)
        goto fail;
    p = JS_VALUE_GET_OBJ(fn);
    if (p->class_id != JS_CLASS_BYTECODE_FUNCTION || !p->u.func.function_bytecode)
        goto fail;
    memset(&e, 0, sizeof(e));
    qjs_ctor_cache_populate(ctx, &e, p, p->u.func.function_bytecode, epoch);
    if (e.mode != QJS_CTOR_MODE_DIRECT_FILL || (uint32_t)e.proto != proto ||
        (uint32_t)e.init_bc != init_bc || e.prop_count != nprops ||
        (uint32_t)e.init_holder != init_holder || (uint32_t)e.fn_proto != fn_proto)
        goto fail;
    c->epoch = epoch;
    t->reval_ok++;
    return 1;
 fail:
    c->fail = epoch;
    t->reval_fail++;
    return 0;
}

/*
 * Revalidates a prototype way whose receiver is a virtual object (an
 * OpEpochOK guard marked Virtual) when its cell is stale: the object's
 * prototype proto, which the guard trusted as the way's holder, must still
 * have the property the get_field / get_field2 at pc of bc names as an own
 * data property at byte offset slot_off of its properties. The receiver's
 * own properties are its layout's, which do not have it. The cell is the
 * way's for real receivers: it is not written. Reads only.
 */
QJS_AOT_EXPORT int32_t qjs_rt_spec_revalidate_virtual(JSContext *ctx, JSValueConst proto,
                                                      uint32_t bc_ptr, uint32_t pc,
                                                      uint32_t slot_off)
{
    const JSFunctionBytecode *b = (const JSFunctionBytecode *)(uintptr_t)bc_ptr;
    JSShapeProperty *prs;
    JSProperty *pr;
    JSObject *p;
    JSAtom atom;

    (void)ctx;
    if (JS_VALUE_GET_TAG(proto) != JS_TAG_OBJECT || !b ||
        pc + 5 > (uint32_t)b->byte_code_len ||
        (b->byte_code_buf[pc] != OP_get_field && b->byte_code_buf[pc] != OP_get_field2))
        return 0;
    atom = get_u32(b->byte_code_buf + pc + 1);
    p = JS_VALUE_GET_OBJ(proto);
    if (!qjs_ic_obj_allows_atom(p, atom))
        return 0;
    prs = find_own_property(&pr, p, atom);
    if (!prs || (prs->flags & JS_PROP_TMASK) != 0 ||
        (uint32_t)((uintptr_t)pr - (uintptr_t)p->prop) != slot_off)
        return 0;
    return 1;
}

/*
 * Materializes the virtual objects of a deopt (QJS_DEOPT_F_VIRTUAL): vs is
 * the buffer's virtual section, which follows the free list (see
 * qjs_deopt_unpack):
 *
 *   - vs[0]: the number of objects (low 32 bits) and of slot references
 *     (high 32 bits);
 *   - per object: its prototype (a borrowed JSValue), its number of
 *     fields nf, then per field two words, the atom in the low 32 bits of
 *     the first and the kind in its high 32 bits, then the value: kind 0 a
 *     borrowed JSValue, kind 1 the index of another object of the section
 *     (a nested virtual object);
 *   - per slot reference, a word: the index of a slot of the buffer (low
 *     32 bits) and the index of the object it holds (high 32 bits).
 *
 * Each object is made once, with its fields in layout order (the shape a
 * constructor template's assignments give: the interpreter's objects of
 * that constructor share it), whatever the number of slots and fields
 * naming it: identity is preserved across slots and inlined frames. Every
 * object is complete (nested references undefined) before the next is
 * allocated, as the allocation may run the GC; the references are patched
 * in after. Every slot reference gets a reference of its own. The slots
 * were dup'd and the free list not yet released, so the borrowed values are
 * alive. Returns false (an exception pending, every object made released)
 * when out of memory.
 */
#define QJS_DEOPT_MAX_VIRTUAL 64

static bool qjs_deopt_materialize(JSContext *ctx, JSValue *slots, uint32_t n,
                                  const uint64_t *vs, uint32_t knobs)
{
    QJSDeoptStress *st = &qjs_deopt_stress;
    uint32_t nobj = (uint32_t)vs[0], nref = (uint32_t)(vs[0] >> 32);
    JSValue objs[QJS_DEOPT_MAX_VIRTUAL];
    const uint64_t *p, *q;
    uint32_t i, k;

    if (nobj > QJS_DEOPT_MAX_VIRTUAL) {
        assert(!"deopt: too many virtual objects");
        abort();
    }

    p = vs + 1;
    for (i = 0; i < nobj; i++) {
        uint32_t atoms[QJS_CTOR_SHAPE_MAX_PROPS];
        JSValue vals[QJS_CTOR_SHAPE_MAX_PROPS], proto;
        uint32_t nf = (uint32_t)p[1];

        if (nf > QJS_CTOR_SHAPE_MAX_PROPS) {
            assert(!"deopt: a virtual object with too many fields");
            abort();
        }
        memcpy(&proto, &p[0], sizeof(proto));
        for (k = 0; k < nf; k++) {
            /* QJS_DEOPT_KNOB_VIRT_REORDER (mutation tests) pairs the
               atoms with the values in reverse order. */
            uint32_t kv = (knobs & QJS_DEOPT_KNOB_VIRT_REORDER) ? nf - 1 - k : k;
            const uint64_t *fw = p + 2 + 2 * kv;
            JSValue v;

            atoms[k] = (uint32_t)p[2 + 2 * k];
            memcpy(&v, &fw[1], sizeof(v));
            if ((uint32_t)(fw[0] >> 32) != 0)
                vals[k] = JS_UNDEFINED;
            else if (knobs & QJS_DEOPT_KNOB_VIRT_NODUP)
                vals[k] = v; /* mutation tests: a reference too few */
            else
                vals[k] = js_dup(v);
        }
        objs[i] = qjs_rt_new_shape_obj(ctx, (uint32_t)(uintptr_t)JS_VALUE_GET_PTR(proto),
                                       (int32_t)nf, atoms, vals);
        if (unlikely(JS_IsException(objs[i]))) {
            while (i-- > 0)
                JS_FreeValue(ctx, objs[i]);
            return false;
        }
        p += 2 + 2 * nf;
    }
    q = p;

    p = vs + 1;
    for (i = 0; i < nobj; i++) {
        uint32_t nf = (uint32_t)p[1];
        JSObject *o = JS_VALUE_GET_OBJ(objs[i]);

        for (k = 0; k < nf; k++) {
            const uint64_t *fw = p + 2 + 2 * k;

            if ((uint32_t)(fw[0] >> 32) != 0) {
                uint32_t j = (uint32_t)fw[1];
                assert(j < nobj);
                o->prop[k].u.value = js_dup(objs[j]);
            }
        }
        p += 2 + 2 * nf;
    }

    for (i = 0; i < nref; i++) {
        uint32_t s = (uint32_t)q[i], j = (uint32_t)(q[i] >> 32);
        assert(s < n && j < nobj);
        slots[s] = js_dup(objs[j]);
    }
    for (i = 0; i < nobj; i++)
        JS_FreeValue(ctx, objs[i]);
    st->stats[QJS_DEOPT_STAT_VIRTUAL]++;
    st->mir_stats[QJS_DEOPT_STAT_VIRTUAL]++;
    st->stats[QJS_DEOPT_STAT_VIRTUAL_OBJECTS] += nobj;
    st->mir_stats[QJS_DEOPT_STAT_VIRTUAL_OBJECTS] += nobj;
    return true;
}
