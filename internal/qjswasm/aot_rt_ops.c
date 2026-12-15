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

/* --- Phase 1 qjs_rt_* slow-path exports --- */

/* Errors */

QJS_AOT_EXPORT JSValue qjs_rt_throw_error(JSContext *ctx, uint32_t atom,
                                          int32_t code)
{
    switch (code) {
    case JS_THROW_VAR_RO:
        JS_ThrowTypeErrorReadOnly(ctx, JS_PROP_THROW, (JSAtom)atom);
        break;
    case JS_THROW_VAR_REDECL:
        JS_ThrowSyntaxErrorVarRedeclaration(ctx, (JSAtom)atom);
        break;
    case JS_THROW_VAR_UNINITIALIZED:
        JS_ThrowReferenceErrorUninitialized(ctx, (JSAtom)atom);
        break;
    case JS_THROW_ERROR_DELETE_SUPER:
        JS_ThrowReferenceError(ctx, "unsupported reference to 'super'");
        break;
    case JS_THROW_ERROR_ITERATOR_THROW:
        JS_ThrowTypeError(ctx, "iterator does not have a throw method");
        break;
    case 5:
    case 6:
        {
            JSStackFrame *sf = ctx->rt->current_stack_frame;
            JSFunctionBytecode *b = sf ? JS_GetFunctionBytecode(sf->cur_func) : NULL;
            if (b) {
                JS_ThrowReferenceErrorUninitialized2(ctx, b, (int)atom, code == 6);
            } else {
                JS_ThrowReferenceErrorUninitialized(ctx, JS_ATOM_NULL);
            }
        }
        break;
    case 7:
        JS_ThrowReferenceError(ctx, "'this' can be initialized only once");
        break;
    case 8:
        JS_ThrowTypeError(ctx, "derived class constructor must return an object or undefined");
        break;
    case 9:
        JS_ThrowTypeError(ctx, "class constructors must be invoked with 'new'");
        break;
    case 10:
        JS_ThrowTypeError(ctx, "value has no property");
        break;
    case 11:
        JS_ThrowTypeErrorNotAnObject(ctx);
        break;
    default:
        JS_ThrowInternalError(ctx, "invalid throw var type %d", code);
        break;
    }
    return JS_EXCEPTION;
}

/* Arithmetic / Bitwise / Comparison / Coercion (all JSValue inputs consumed) */

QJS_AOT_EXPORT JSValue qjs_rt_binary_arith(JSContext *ctx, int32_t op,
                                           JSValue a, JSValue b)
{
    switch (op) {
    case OP_sub:
    case OP_mul:
    case OP_div:
    case OP_mod:
    case OP_pow:
        {
            JSValue sp[2] = { a, b };
            if (js_binary_arith_slow(ctx, sp + 2, (OPCodeEnum)op) < 0)
                return JS_EXCEPTION;
            return sp[0];
        }
    default:
        JS_FreeValue(ctx, a);
        JS_FreeValue(ctx, b);
        return JS_ThrowInternalError(ctx, "invalid binary arith op %d", op);
    }
}

QJS_AOT_EXPORT JSValue qjs_rt_binary_bit(JSContext *ctx, int32_t op,
                                         JSValue a, JSValue b)
{
    JSValue sp[2] = { a, b };
    int ret;
    switch (op) {
    case OP_shr:
        ret = js_shr_slow(ctx, sp + 2);
        break;
    case OP_shl:
    case OP_sar:
    case OP_and:
    case OP_or:
    case OP_xor:
        ret = js_binary_logic_slow(ctx, sp + 2, (OPCodeEnum)op);
        break;
    default:
        JS_FreeValue(ctx, a);
        JS_FreeValue(ctx, b);
        return JS_ThrowInternalError(ctx, "invalid binary bit op %d", op);
    }
    if (ret < 0)
        return JS_EXCEPTION;
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_unary(JSContext *ctx, int32_t op, JSValue a)
{
    JSValue sp[1] = { a };
    int ret;
    switch (op) {
    case OP_not:
        ret = js_not_slow(ctx, sp + 1);
        break;
    case OP_neg:
    case OP_plus:
    case OP_inc:
    case OP_dec:
        ret = js_unary_arith_slow(ctx, sp + 1, (OPCodeEnum)op);
        break;
    default:
        JS_FreeValue(ctx, a);
        return JS_ThrowInternalError(ctx, "invalid unary op %d", op);
    }
    if (ret < 0)
        return JS_EXCEPTION;
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_post_inc(JSContext *ctx, int32_t op, JSValue a,
                                       uint32_t out_old)
{
    if (unlikely(op != OP_post_inc && op != OP_post_dec)) {
        JS_FreeValue(ctx, a);
        return JS_ThrowInternalError(ctx, "invalid post_inc op %d", op);
    }
    JSValue sp[2] = { a, JS_UNDEFINED };
    if (js_post_inc_slow(ctx, sp + 1, (OPCodeEnum)op) < 0) {
        JS_FreeValue(ctx, sp[0]);
        return JS_EXCEPTION;
    }
    *(JSValue *)(uintptr_t)out_old = sp[0];
    return sp[1];
}

QJS_AOT_EXPORT JSValue qjs_rt_cmp(JSContext *ctx, int32_t op,
                                  JSValue a, JSValue b)
{
    JSValue sp[2] = { a, b };
    int ret;
    switch (op) {
    case OP_lt:
    case OP_lte:
    case OP_gt:
    case OP_gte:
        ret = js_relational_slow(ctx, sp + 2, (OPCodeEnum)op);
        return ret < 0 ? JS_EXCEPTION : sp[0];
    case OP_eq:
        ret = js_eq_slow(ctx, sp + 2, false);
        return ret < 0 ? JS_EXCEPTION : sp[0];
    case OP_neq:
        ret = js_eq_slow(ctx, sp + 2, true);
        return ret < 0 ? JS_EXCEPTION : sp[0];
    case OP_strict_eq:
        js_strict_eq_slow(ctx, sp + 2, false);
        return sp[0];
    case OP_strict_neq:
        js_strict_eq_slow(ctx, sp + 2, true);
        return sp[0];
    case OP_in:
        ret = js_operator_in(ctx, sp + 2);
        if (ret < 0) {
            JS_FreeValue(ctx, a);
            JS_FreeValue(ctx, b);
            return JS_EXCEPTION;
        }
        return sp[0];
    case OP_private_in:
        ret = js_operator_private_in(ctx, sp + 2);
        if (ret < 0) {
            JS_FreeValue(ctx, a);
            JS_FreeValue(ctx, b);
            return JS_EXCEPTION;
        }
        return sp[0];
    case OP_instanceof:
        ret = js_operator_instanceof(ctx, sp + 2);
        if (ret < 0) {
            JS_FreeValue(ctx, a);
            JS_FreeValue(ctx, b);
            return JS_EXCEPTION;
        }
        return sp[0];
    default:
        JS_FreeValue(ctx, a);
        JS_FreeValue(ctx, b);
        return JS_ThrowInternalError(ctx, "invalid cmp op %d", op);
    }
}

/*
 * Consumes lhs and rhs. Runs JS_IsInstanceOf and populates a 4-way IC entry
 * when rhs is a standard bytecode function with resolved own data `prototype`
 * and an unoverridden non-writable/non-configurable Function.prototype[Symbol.hasInstance].
 */
QJS_AOT_EXPORT JSValue qjs_rt_instanceof_ic(JSContext *ctx,
                                            JSValue lhs, JSValue rhs,
                                            uint32_t ic)
{
    int ret = JS_IsInstanceOf(ctx, lhs, rhs);
    if (ret >= 0 && ic && JS_VALUE_GET_TAG(rhs) == JS_TAG_OBJECT) {
        JSObject *rhs_p = JS_VALUE_GET_OBJ(rhs);
        uint32_t sid = rhs_p->shape->shape_id;
        if (rhs_p->class_id == JS_CLASS_BYTECODE_FUNCTION &&
            !rhs_p->is_exotic &&
            sid != 0 && sid != QJS_AOT_IC_MEGAMORPHIC) {
            bool has_std_has_instance = false;
            JSProperty *pr = NULL;
            JSShapeProperty *prs =
                find_own_property(&pr, rhs_p, JS_ATOM_Symbol_hasInstance);
            if (!prs) {
                for (JSObject *cur = rhs_p->shape->proto; cur != NULL;
                     cur = cur->shape->proto) {
                    if (cur->is_exotic || !cur->is_prototype)
                        break;
                    prs = find_own_property(&pr, cur, JS_ATOM_Symbol_hasInstance);
                    if (prs) {
                        if ((prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE |
                                           JS_PROP_CONFIGURABLE)) == 0 &&
                            JS_VALUE_GET_TAG(pr->u.value) == JS_TAG_OBJECT) {
                            JSObject *fn_p = JS_VALUE_GET_OBJ(pr->u.value);
                            if (fn_p->class_id == JS_CLASS_C_FUNCTION &&
                                fn_p->u.cfunc.cproto == JS_CFUNC_generic &&
                                fn_p->u.cfunc.c_function.generic == js_function_hasInstance) {
                                has_std_has_instance = true;
                            }
                        }
                        break;
                    }
                }
            }
            if (has_std_has_instance) {
                JSProperty *proto_pr = NULL;
                JSShapeProperty *proto_prs =
                    find_own_property(&proto_pr, rhs_p, JS_ATOM_prototype);
                if (proto_prs && (proto_prs->flags & JS_PROP_TMASK) == 0) {
                    uint32_t epoch = ctx->rt->proto_epoch;
                    if (unlikely(epoch == 0)) {
                        ctx->rt->proto_epoch = 1;
                        epoch = 1;
                    }
                    uint32_t slot_off =
                        (uint32_t)((uintptr_t)proto_pr - (uintptr_t)rhs_p->prop);
                    QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                    if (slot->e[0].shape_id != QJS_AOT_IC_MEGAMORPHIC) {
                        bool filled = false;
                        for (int i = 0; i < QJS_AOT_IC_WAYS; i++) {
                            if (slot->e[i].shape_id == 0 ||
                                slot->e[i].shape_id == sid) {
                                slot->e[i].shape_id = sid;
                                slot->e[i].slot_offset = slot_off;
                                slot->e[i].proto_epoch = epoch;
                                slot->e[i].holder_ptr = 0;
                                filled = true;
                                break;
                            }
                        }
                        if (!filled) {
                            for (int i = 0; i < QJS_AOT_IC_WAYS; i++)
                                slot->e[i].shape_id = QJS_AOT_IC_MEGAMORPHIC;
                        }
                    }
                }
            }
        }
    }
    JS_FreeValue(ctx, lhs);
    JS_FreeValue(ctx, rhs);
    if (ret < 0)
        return JS_EXCEPTION;
    return js_bool(ret);
}

QJS_AOT_EXPORT int32_t qjs_rt_to_bool(JSContext *ctx, JSValue v)
{
    return JS_ToBoolFree(ctx, v) ? 1 : 0;
}

QJS_AOT_EXPORT JSValue qjs_rt_typeof(JSContext *ctx, JSValue v)
{
    JSAtom atom = js_operator_typeof(ctx, v);
    JS_FreeValue(ctx, v);
    return JS_AtomToString(ctx, atom);
}

QJS_AOT_EXPORT JSValue qjs_rt_typeof_is(JSContext *ctx, JSValue v,
                                        int32_t is_func)
{
    JSAtom atom = js_operator_typeof(ctx, v);
    JS_FreeValue(ctx, v);
    JSAtom target = is_func ? JS_ATOM_function : JS_ATOM_undefined;
    return js_bool(atom == target);
}

QJS_AOT_EXPORT JSValue qjs_rt_to_object(JSContext *ctx, JSValue v)
{
    if (JS_VALUE_GET_TAG(v) == JS_TAG_OBJECT)
        return v;
    JSValue ret = JS_ToObject(ctx, v);
    JS_FreeValue(ctx, v);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_to_propkey(JSContext *ctx, JSValue v)
{
    switch (JS_VALUE_GET_TAG(v)) {
    case JS_TAG_INT:
    case JS_TAG_STRING:
    case JS_TAG_SYMBOL:
        return v;
    default:
        {
            JSValue ret = JS_ToPropertyKey(ctx, v);
            JS_FreeValue(ctx, v);
            return ret;
        }
    }
}

/* Fields / Arrays / Globals / Refs */

/* Records an own or prototype data hit of a get in the site's 4-way IC. */
static inline void qjs_get_ic_fill(JSRuntime *rt, uint32_t ic, uint32_t sid,
                                   JSObject *holder, JSObject *orig_p,
                                   uint32_t slot_off, JSValueConst val)
{
    QJSAOTPropIC *site = (QJSAOTPropIC *)(uintptr_t)ic;
    /* Keep way zero megamorphic for speculation. MIR still probes the
     * other three ways, so reuse them for recurring receiver shapes.
     * Map each shape to one way so an expired prototype hit
     * is refreshed in place. No value hints are consumed at such sites. */
    if (site->e[0].shape_id == QJS_AOT_IC_MEGAMORPHIC) {
        if (sid != 0 && sid != QJS_AOT_IC_MEGAMORPHIC) {
            QJSAOTPropICEntry *e = &site->e[1 + sid % (QJS_AOT_IC_WAYS - 1)];
            e->shape_id = sid;
            e->slot_offset = slot_off;
            e->proto_epoch = holder == orig_p ? 0 : qjs_aot_proto_fill_epoch(rt);
            e->holder_ptr = holder == orig_p ? 0 : (uint32_t)(uintptr_t)holder;
        }
        return;
    }
    if (holder == orig_p) {
        uint32_t val_hint = 4u;
        int vtag = JS_VALUE_GET_TAG(val);
        if (vtag == JS_TAG_INT)
            val_hint = 1u;
        else if (JS_TAG_IS_FLOAT64(vtag))
            val_hint = 2u;
        qjs_aot_ic_fill(site, sid, slot_off,
                        val_hint, 0);
    } else {
        qjs_aot_ic_fill(site, sid, slot_off,
                        qjs_aot_proto_fill_epoch(rt),
                        (uint32_t)(uintptr_t)holder);
    }
}

/* Calls the getter of the accessor property pr with this_obj, as
 * JS_GetPropertyInternal does. */
static inline JSValue qjs_call_getter(JSContext *ctx, JSProperty *pr,
                                      JSValueConst this_obj)
{
    JSObject *getter = pr->u.getset.getter;
    if (!getter)
        return JS_UNDEFINED;
    /* The getter may remove the property: hold the function. */
    return JS_CallFree(ctx, js_dup(JS_MKPTR(JS_TAG_OBJECT, getter)),
                       this_obj, 0, NULL);
}

/* Borrows obj. Looks the property up in the receiver, then in the
 * megamorphic cache, then along the prototype chain; populates the site's
 * 4-way IC on an own or prototype data hit and the megamorphic cache on a
 * prototype data, prototype getter or absent result. Own properties are not
 * put in the megamorphic cache: find_own_property on the receiver's shape,
 * which the caller has just touched, is as cheap as a probe. */
QJS_AOT_EXPORT JSValue qjs_rt_get_field_ic(JSContext *ctx, JSValueConst obj,
                                           JSAtom atom, uint32_t ic)
{
    JSValueConst orig_obj = obj;
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        JSRuntime *rt = ctx->rt;
        JSObject *orig_p = JS_VALUE_GET_OBJ(obj);
        JSObject *p = orig_p;
        bool cacheable_chain = qjs_ic_obj_allows_atom(orig_p, atom);
        uint32_t sid = orig_p->shape->shape_id;
        for (;;) {
            JSProperty *pr;
            JSShapeProperty *prs = find_own_property(&pr, p, atom);
            if (prs) {
                uint32_t slot_off = (uint32_t)((uintptr_t)pr - (uintptr_t)p->prop);
                bool cacheable = cacheable_chain &&
                                 (p == orig_p || qjs_ic_obj_allows_atom(p, atom));
                if (unlikely(prs->flags & JS_PROP_TMASK)) {
                    if ((prs->flags & JS_PROP_TMASK) != JS_PROP_GETSET)
                        break;
                    /* Cache before calling: the getter may change the chain. */
                    if (cacheable && p != orig_p)
                        qjs_mega_insert(rt, sid, atom, slot_off,
                                        (uint32_t)(uintptr_t)p, prs->flags);
                    return qjs_call_getter(ctx, pr, orig_obj);
                }
                if (likely(cacheable)) {
                    if (ic)
                        qjs_get_ic_fill(rt, ic, sid, p, orig_p, slot_off,
                                        pr->u.value);
                    if (p != orig_p)
                        qjs_mega_insert(rt, sid, atom, slot_off,
                                        (uint32_t)(uintptr_t)p, prs->flags);
                }
                return js_dup(pr->u.value);
            }
            if (unlikely(!qjs_ic_obj_allows_atom(p, atom))) {
                obj = JS_MKPTR(JS_TAG_OBJECT, p);
                break;
            }
            if (p == orig_p && likely(cacheable_chain && sid != 0)) {
                /* Not an own property: the rest of the lookup depends only
                 * on sid and the prototype chain, which the megamorphic
                 * cache validates. */
                const QJSMegaCacheEntry *me = qjs_mega_find(rt, sid, atom);
                if (me) {
                    if (me->holder_ptr == QJS_MEGA_HOLDER_ABSENT)
                        return JS_UNDEFINED;
                    JSObject *holder = (JSObject *)(uintptr_t)me->holder_ptr;
                    JSProperty *hpr = (JSProperty *)((uint8_t *)holder->prop +
                                                     me->slot_offset);
                    if ((me->flags & JS_PROP_TMASK) == JS_PROP_GETSET)
                        return qjs_call_getter(ctx, hpr, orig_obj);
                    if (ic)
                        qjs_get_ic_fill(rt, ic, sid, holder, orig_p,
                                        me->slot_offset, hpr->u.value);
                    return js_dup(hpr->u.value);
                }
            }
            p = p->shape->proto;
            if (!p) {
                if (cacheable_chain)
                    qjs_mega_insert(rt, sid, atom, 0, QJS_MEGA_HOLDER_ABSENT, 0);
                return JS_UNDEFINED;
            }
        }
    } else if (ic &&
               (JS_VALUE_GET_TAG(obj) == JS_TAG_STRING ||
                JS_VALUE_GET_TAG(obj) == JS_TAG_STRING_ROPE) &&
               atom != JS_ATOM_length && !__JS_AtomIsTaggedInt(atom)) {
        JSValueConst proto_val = ctx->class_proto[JS_CLASS_STRING];
        if (likely(JS_VALUE_GET_TAG(proto_val) == JS_TAG_OBJECT)) {
            JSObject *p = JS_VALUE_GET_OBJ(proto_val);
            for (;;) {
                JSProperty *pr;
                JSShapeProperty *prs = find_own_property(&pr, p, atom);
                if (prs) {
                    if (unlikely(prs->flags & JS_PROP_TMASK))
                        break;
                    if (likely(qjs_ic_obj_allows_atom(p, atom))) {
                        /* Ensure every prototype on the lookup chain is marked
                         * is_prototype so shape/proto mutations bump proto_epoch
                         * even if no boxed `new String()` instance exists yet. */
                        for (JSObject *c = JS_VALUE_GET_OBJ(proto_val); c != NULL; c = c->shape->proto) {
                            c->is_prototype = 1;
                            if (c == p)
                                break;
                        }
                        uint32_t epoch = ctx->rt->proto_epoch;
                        if (unlikely(epoch == 0)) {
                            ctx->rt->proto_epoch = 1;
                            epoch = 1;
                        }
                        uint32_t slot_off = (uint32_t)((uintptr_t)pr - (uintptr_t)p->prop);
                        qjs_aot_ic_fill((QJSAOTPropIC *)(uintptr_t)ic,
                                        QJS_AOT_IC_STRING_SHAPE, slot_off,
                                        epoch, (uint32_t)(uintptr_t)p);
                    }
                    return js_dup(pr->u.value);
                }
                if (unlikely(!qjs_ic_obj_allows_atom(p, atom)))
                    break;
                p = p->shape->proto;
                if (!p)
                    return JS_UNDEFINED;
            }
        }
    }
    return JS_GetPropertyInternal(ctx, obj, atom, orig_obj, false);
}

static void qjs_call_ic_set_megamorphic(QJSAOTPropIC *ic)
{
    for (int i = 0; i < QJS_AOT_IC_WAYS; i++)
        ic->e[i].shape_id = QJS_AOT_IC_MEGAMORPHIC;
}

/* Borrows fn. Records up to 4 live bytecode function targets into ic for
 * Tier 1.5 standalone OpCall/OpTailCall specialization. Entries hold the
 * function's address, so the recorded function is pinned (p->aot_pinned):
 * freeing it bumps rt->proto_epoch, which invalidates the entry (ABA safety),
 * and its bytecode is marked QJS_AOT_BC_CALL_IC, so freeing the bytecode bumps
 * it too. Only the recorded function object is pinned, not every closure of
 * its bytecode: freeing other closures leaves proto_epoch, and so every
 * prototype IC entry of the runtime, alone. A pinned function that is freed
 * marks its bytecode QJS_AOT_BC_CHURN: a closure created per call, which no
 * entry keyed by function address can predict. A site that calls such a
 * closure goes megamorphic instead of pinning, and bumping for, each one. */
QJS_AOT_EXPORT void qjs_rt_record_call_ic(JSContext *ctx, JSValueConst fn,
                                          uint32_t ic_addr)
{
    if (!ic_addr || JS_VALUE_GET_TAG(fn) != JS_TAG_OBJECT)
        return;
    JSObject *p = JS_VALUE_GET_OBJ(fn);
    if (p->class_id != JS_CLASS_BYTECODE_FUNCTION)
        return;
    JSFunctionBytecode *b = p->u.func.function_bytecode;
    if (!b)
        return;
    QJSAOTPropIC *ic = (QJSAOTPropIC *)(uintptr_t)ic_addr;
    if (ic->e[0].shape_id == QJS_AOT_IC_MEGAMORPHIC)
        return;
    uint32_t fn_ptr = (uint32_t)(uintptr_t)p;
    uint32_t bc_ptr = (uint32_t)(uintptr_t)b;
    uint32_t epoch = ctx->rt->proto_epoch;
    if (unlikely(epoch == 0)) {
        ctx->rt->proto_epoch = 1;
        epoch = 1;
    }
    if (unlikely((b->aot_inlined & QJS_AOT_BC_CHURN) && !p->aot_pinned)) {
        qjs_call_ic_set_megamorphic(ic);
        return;
    }
    for (int i = 0; i < QJS_AOT_IC_WAYS; i++) {
        if (ic->e[i].shape_id == fn_ptr) {
            ic->e[i].slot_offset = bc_ptr;
            ic->e[i].proto_epoch = epoch;
            ic->e[i].holder_ptr = 0;
            b->aot_inlined |= QJS_AOT_BC_CALL_IC;
            p->aot_pinned = 1;
            return;
        }
    }
    for (int i = 0; i < QJS_AOT_IC_WAYS; i++) {
        if (ic->e[i].shape_id == 0 || ic->e[i].proto_epoch != epoch) {
            ic->e[i].shape_id = fn_ptr;
            ic->e[i].slot_offset = bc_ptr;
            ic->e[i].proto_epoch = epoch;
            ic->e[i].holder_ptr = 0;
            b->aot_inlined |= QJS_AOT_BC_CALL_IC;
            p->aot_pinned = 1;
            return;
        }
    }
    qjs_call_ic_set_megamorphic(ic);
}

static inline bool qjs_proto_chain_allows_create(JSObject *proto, JSAtom atom)
{
    for (JSObject *cur = proto; cur != NULL; cur = cur->shape->proto) {
        if (unlikely(cur->is_exotic))
            return false;
        JSProperty *pr;
        JSShapeProperty *prs = find_own_property(&pr, cur, atom);
        if (prs) {
            return (prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE)) == JS_PROP_WRITABLE;
        }
    }
    return true;
}

/* Consumes obj and val. Populates 4-way polymorphic IC on own writable data hit. */
QJS_AOT_EXPORT int32_t qjs_rt_put_field_ic(JSContext *ctx, JSValue obj,
                                           JSAtom atom, JSValue val,
                                           uint32_t ic)
{
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        if (likely(qjs_ic_obj_allows_atom(p, atom))) {
            JSProperty *pr;
            JSShapeProperty *prs = find_own_property(&pr, p, atom);
            if (prs && likely((prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE |
                                             JS_PROP_LENGTH)) == JS_PROP_WRITABLE)) {
                if (ic) {
                    uint32_t sid = p->shape->shape_id;
                    uint32_t slot_off = (uint32_t)((uintptr_t)pr - (uintptr_t)p->prop);
                    qjs_aot_ic_fill((QJSAOTPropIC *)(uintptr_t)ic,
                                    sid, slot_off, 0, 0);
                }
                set_value(ctx, &pr->u.value, val);
                JS_FreeValue(ctx, obj);
                return 0;
            }
            /* Fast hashed shape-transition path for creating new own data properties
             * (e.g. inside constructors) without entering JS_SetPropertyInternal2. */
            if (!prs && likely(p->extensible && !p->is_exotic && !p->is_prototype &&
                               p->shape->is_hashed && p->shape->deleted_prop_count == 0 &&
                               !__JS_AtomIsTaggedInt(atom)) &&
                likely(qjs_proto_chain_allows_create(p->shape->proto, atom))) {
                JSShape *old_sh = p->shape;
                if (old_sh->prop_count == 0)
                    qjs_keep_shape(ctx->rt, old_sh);
                JSShape *new_sh = find_hashed_shape_prop(ctx->rt, old_sh, atom, JS_PROP_C_W_E);
                if (likely(new_sh != NULL && new_sh->deleted_prop_count == 0)) {
                    if (new_sh->prop_size > old_sh->prop_size) {
                        JSProperty *new_prop = js_realloc_obj_prop(
                            ctx, p, old_sh->prop_count, new_sh->prop_size);
                        if (unlikely(!new_prop)) {
                            JS_FreeValue(ctx, val);
                            JS_FreeValue(ctx, obj);
                            return -1;
                        }
                        p->prop = new_prop;
                    }
                    js_dup_shape(new_sh);
                    js_free_shape(ctx->rt, old_sh);
                    p->shape = new_sh;
                    p->prop[new_sh->prop_count - 1].u.value = val;
                    JS_FreeValue(ctx, obj);
                    return 0;
                }
                if (new_sh == NULL) {
                    /* No shape has this layout yet (the object is the first
                     * to get it, or grows its own shape in place): add the
                     * property as JS_SetPropertyInternal2 would, without
                     * walking the chain again. */
                    JSProperty *npr = add_property(ctx, p, atom, JS_PROP_C_W_E);
                    if (unlikely(!npr)) {
                        JS_FreeValue(ctx, val);
                        JS_FreeValue(ctx, obj);
                        return -1;
                    }
                    npr->u.value = val;
                    qjs_keep_shape(ctx->rt, p->shape);
                    JS_FreeValue(ctx, obj);
                    return 0;
                }
            }
        }
    }
    int ret = JS_SetPropertyInternal2(ctx, obj, atom, val, obj,
                                      JS_PROP_THROW_STRICT);
    JS_FreeValue(ctx, obj);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes key. */
QJS_AOT_EXPORT JSValue qjs_rt_get_array_el(JSContext *ctx, JSValueConst obj,
                                           JSValue key)
{
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT &&
               JS_VALUE_GET_TAG(key) == JS_TAG_INT)) {
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        uint32_t idx = (uint32_t)JS_VALUE_GET_INT(key);
        JSValue val;
        if (likely(p->class_id == JS_CLASS_ARRAY && idx < p->u.array.count))
            return js_dup(p->u.array.u.values[idx]);
        if (js_get_fast_array_element(ctx, p, idx, &val))
            return val;
    }
    return JS_GetPropertyValue(ctx, obj, key);
}

/* Consumes obj, key, val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_array_el(JSContext *ctx, JSValue obj,
                                           JSValue key, JSValue val)
{
    if (likely(JS_VALUE_GET_TAG(key) == JS_TAG_INT &&
               JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        uint32_t idx = (uint32_t)JS_VALUE_GET_INT(key);
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        if (likely(p->class_id == JS_CLASS_ARRAY && idx < p->u.array.count)) {
            qjs_array_note_store(p, val);
            set_value(ctx, &p->u.array.u.values[idx], val);
            JS_FreeValue(ctx, obj);
            return 0;
        }
    }
    int ret = JS_SetPropertyValue(ctx, obj, key, val, JS_PROP_THROW_STRICT);
    JS_FreeValue(ctx, obj);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_field(JSContext *ctx, JSValueConst obj,
                                           JSAtom atom, JSValue val)
{
    if (likely(JS_VALUE_GET_TAG(obj) == JS_TAG_OBJECT)) {
        JSObject *p = JS_VALUE_GET_OBJ(obj);
        JSShape *old_sh = p->shape;
        if (likely(p->extensible && !p->is_exotic && !p->is_prototype &&
                   old_sh->is_hashed && old_sh->deleted_prop_count == 0 &&
                   !__JS_AtomIsTaggedInt(atom))) {
            JSProperty *pr;
            if (likely(old_sh->prop_count == 0 || !find_own_property(&pr, p, atom))) {
                JSShape *new_sh = find_hashed_shape_prop(ctx->rt, old_sh, atom, JS_PROP_C_W_E);
                if (likely(new_sh != NULL && new_sh->deleted_prop_count == 0)) {
                    if (unlikely(new_sh->prop_size > old_sh->prop_size)) {
                        JSProperty *new_prop = js_realloc_obj_prop(
                            ctx, p, old_sh->prop_count, new_sh->prop_size);
                        if (unlikely(!new_prop)) {
                            JS_FreeValue(ctx, val);
                            return -1;
                        }
                        p->prop = new_prop;
                    }
                    js_dup_shape(new_sh);
                    js_free_shape(ctx->rt, old_sh);
                    p->shape = new_sh;
                    p->prop[new_sh->prop_count - 1].u.value = val;
                    return 0;
                }
            }
        }
    }
    int ret = JS_DefinePropertyValue(ctx, obj, atom, val,
                                     JS_PROP_C_W_E | JS_PROP_THROW);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj and key, consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_array_el(JSContext *ctx, JSValueConst obj,
                                              JSValueConst key, JSValue val)
{
    int ret = JS_DefinePropertyValueValue(ctx, obj, js_dup(key), val,
                                          JS_PROP_C_W_E | JS_PROP_THROW);
    return ret < 0 ? -1 : 0;
}

/* Consumes obj and prop. */
QJS_AOT_EXPORT JSValue qjs_rt_delete(JSContext *ctx, JSValue obj, JSValue prop)
{
    JSValue sp[2] = { obj, prop };
    if (js_operator_delete(ctx, sp + 2) < 0) {
        JS_FreeValue(ctx, obj);
        JS_FreeValue(ctx, prop);
        return JS_EXCEPTION;
    }
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_delete_var(JSContext *ctx, JSAtom atom)
{
    int ret = JS_DeleteGlobalVar(ctx, atom);
    if (unlikely(ret < 0))
        return JS_EXCEPTION;
    return js_bool(ret);
}

/*
 * Global constant speculation. Tier 1.5 code embeds the value of a watched
 * global `var` (QJS_PROP_AOT_WATCH) and guards it with a cell of
 * rt->aot_gconst: it uses the embedded value while cell.valid is 1 and runs
 * the ordinary global variable IC otherwise. Go allocates cells (reusing a
 * valid one for the same holder and atom) while it reads IC feedback; C only
 * clears them. A cell is never revalidated, so a stale one can only send
 * compiled code to its slow path.
 *
 * Every write to a watched var passes qjs_gconst_store: a write that changes
 * the value clears the var's cells and stops watching it. Tier 1 and Tier 1.5
 * ICs never cache a watched property for writing (they skip JS_PROP_LENGTH),
 * so a var that changes value pays one slow write and is cached after that.
 * The first store into a var that still holds `undefined` and has no valid
 * cell (`var x = 1` runs define_var, then put_var) keeps it watched.
 */
#define QJS_AOT_GCONST_CAP 1024

typedef struct QJSAOTGConstCell {
    uint32_t valid; /* 1 until the property's value changes */
    JSAtom atom;
    uint32_t holder; /* JSObject* of the global object */
} QJSAOTGConstCell;

#define QJS_AOT_ECELL_CAP 4096

/* An epoch cell of Tier 1.5 code; see "Epoch cells" below. */
typedef struct QJSAOTEpochCell {
    uint32_t epoch;  /* rt->proto_epoch the site's assumptions hold at; 0 = none */
    uint32_t fail;   /* rt->proto_epoch at which revalidation last failed */
    uint32_t gen;    /* QJSAOTGConstTable.target_gen when Go allocated the cell */
    uint32_t budget; /* functions revalidation may still pin */
} QJSAOTEpochCell;

/* The gconst cells, then the epoch cells. Go reads both regions (layout in
   aot/speculate_gconst.go and aot/speculate_epoch.go). */
typedef struct QJSAOTGConstTable {
    uint32_t count;
    uint32_t cap;
    QJSAOTGConstCell cells[QJS_AOT_GCONST_CAP];
    uint32_t target_gen; /* bumped when a QJS_AOT_BC_TARGET bytecode is freed */
    uint32_t ecount;
    uint32_t ecap;
    /* qjs_rt_spec_revalidate outcomes (test diagnostics): assumptions found
       to hold, found broken, and calls answered from the cell alone. */
    uint32_t reval_ok;
    uint32_t reval_fail;
    uint32_t reval_skip;
    uint32_t ereserved[2];
    QJSAOTEpochCell ecells[QJS_AOT_ECELL_CAP];
} QJSAOTGConstTable;

static void qjs_gconst_ensure(JSRuntime *rt)
{
    if (likely(rt->aot_gconst != NULL))
        return;
    QJSAOTGConstTable *t = js_mallocz_rt(rt, sizeof(*t));
    if (t) {
        t->cap = QJS_AOT_GCONST_CAP;
        t->ecap = QJS_AOT_ECELL_CAP;
        rt->aot_gconst = t;
    }
}

static void qjs_free_gconst(JSRuntime *rt)
{
    if (rt->aot_gconst) {
        js_free_rt(rt, rt->aot_gconst);
        rt->aot_gconst = NULL;
    }
}

/* Clears the cells of holder's atom. Returns true if one was valid. */
static bool qjs_gconst_clear(JSRuntime *rt, JSObject *holder, JSAtom atom)
{
    QJSAOTGConstTable *t = rt->aot_gconst;
    bool hit = false;
    if (!t)
        return false;
    uint32_t h = (uint32_t)(uintptr_t)holder;
    for (uint32_t i = 0; i < t->count; i++) {
        QJSAOTGConstCell *c = &t->cells[i];
        if (c->valid && c->atom == atom && c->holder == h) {
            c->valid = 0;
            hit = true;
        }
    }
    return hit;
}

static void qjs_gconst_invalidate(JSRuntime *rt, JSObject *holder, JSAtom atom)
{
    qjs_gconst_clear(rt, holder, atom);
}

/* Called when a context releases its global object: an object allocated
   later at the same address must not match its cells. */
static void qjs_gconst_invalidate_holder(JSRuntime *rt, JSObject *holder)
{
    QJSAOTGConstTable *t = rt->aot_gconst;
    if (!t)
        return;
    uint32_t h = (uint32_t)(uintptr_t)holder;
    for (uint32_t i = 0; i < t->count; i++) {
        if (t->cells[i].holder == h)
            t->cells[i].valid = 0;
    }
}

/* Stops watching *pprs of p and clears its cells. */
static int qjs_gconst_unwatch(JSContext *ctx, JSObject *p, JSShapeProperty **pprs)
{
    qjs_gconst_clear(ctx->rt, p, (*pprs)->atom);
    if (js_shape_prepare_update(ctx, p, pprs))
        return -1;
    (*pprs)->flags &= ~QJS_PROP_AOT_WATCH;
    return 0;
}

/* Write barrier of a watched var about to change from old_val to new_val. */
static int qjs_gconst_store(JSContext *ctx, JSObject *p, JSShapeProperty *prs,
                            JSValueConst old_val, JSValueConst new_val)
{
    if (memcmp(&old_val, &new_val, sizeof(JSValue)) == 0)
        return 0;
    if (!qjs_gconst_clear(ctx->rt, p, prs->atom) && JS_IsUndefined(old_val))
        return 0; /* initializing store */

    /* Clearing the watch flag only lets ICs cache the var for writing, and
       no IC refers to it for writing yet, so the shape keeps its shape_id
       when p is its only user: a var first changing late would otherwise
       invalidate every global IC and Tier 1.5 global guard. A shape with a
       twin (another live shape of the same layout, which may share its
       shape_id) gets a new shape_id, and the shape leaves the hash table so
       no later shape takes its now different layout's shape_id from it. */
    JSShape *sh = p->shape;
    if (JS_REF_COUNT(sh) == 1 && qjs_live_twin_shape_id(ctx->rt, sh) == 0) {
        if (sh->is_hashed) {
            js_shape_hash_unlink(ctx->rt, sh);
            sh->is_hashed = false;
        }
    } else if (js_shape_prepare_update(ctx, p, &prs)) {
        return -1;
    }
    prs->flags &= ~QJS_PROP_AOT_WATCH;
    return 0;
}

/*
 * Epoch cells.
 *
 * A guard of Tier 1.5 code that trusts addresses it was compiled against --
 * the prototype holding an inlined method, the function object an inline or
 * direct call compares its callee with -- is valid while rt->proto_epoch has
 * not changed since the assumptions were checked: every change to a
 * prototype (property added, reconfigured or deleted, prototype set, object
 * freed) bumps it, and so does freeing a function such code compares
 * against (aot_pinned, or QJS_AOT_BC_SPEC on its bytecode). Tier 1.5 code is
 * never recompiled, so a guard comparing with the epoch it was compiled at
 * would fail forever after one unrelated bump. Such a guard compares with an
 * epoch cell instead, and on a mismatch calls qjs_rt_spec_revalidate, which
 * checks the site's assumptions again from live objects and, if they still
 * hold, stores the current epoch in the cell.
 *
 * What the site assumes, while cell.epoch == rt->proto_epoch:
 *  (H) holder != 0: for every receiver whose shape_id is the one the site
 *      compared, `atom` is not an own property and is found, as a data
 *      property, at byte offset slot_off of the properties of the prototype
 *      at address holder, with every object up to it passing
 *      qjs_ic_obj_allows_atom. The receiver's own properties and prototype
 *      are fixed by its shape_id, which names one layout for the whole life of
 *      the runtime (qjs_assign_shape_id). The rest of the chain is made of
 *      is_prototype objects (js_new_shape_nohash marks them), whose changes
 *      and death bump proto_epoch. This is the per-site IC's own argument for
 *      its prototype entries (qjs_aot_proto_entry_valid), and revalidation
 *      performs the same lookup qjs_rt_get_field_ic does, from a live
 *      receiver, so a holder freed and reallocated at the same address is
 *      never trusted: the walk only follows live pointers.
 *  (F) callee_bc != 0: the object at address expected_func is a bytecode
 *      function whose function_bytecode is callee_bc, the bytecode the code
 *      was compiled from. Revalidation reads it from a value the compiled
 *      code holds (it compared equal to expected_func), so the object is
 *      live; it then pins the object, so that its death bumps proto_epoch
 *      and fails the cell again. The bytecode pointer itself cannot be a
 *      different bytecode at a reused address: installing Tier 1.5 code
 *      marks every bytecode it inlines or calls directly QJS_AOT_BC_TARGET,
 *      freeing such a bytecode bumps target_gen, and a cell revalidates only
 *      while target_gen is the value it had when Go allocated the cell, as
 *      it read the feedback. Between that read and the mark, nothing the
 *      code trusts can have been freed: the install re-verifies every
 *      target live and drops the code if proto_epoch moved since the read
 *      (verifyLiveTargets), and marks the targets in the same call. So
 *      callee_bc names the compiled bytecode, and an object allocated later at expected_func
 *      passes only if it is another closure of that bytecode, which the
 *      inlined body serves correctly: it reads var_refs through the callee
 *      it was given.
 *
 * Pinning the object only makes its own death bump the epoch. A bytecode
 * marked QJS_AOT_BC_CHURN (a pinned closure of it died: likely one closure
 * per call) is not pinned again, as qjs_rt_record_call_ic decides, and each
 * cell may pin at most `budget` objects: a site whose function keeps dying
 * would otherwise bump proto_epoch, and fail every prototype IC of the
 * runtime, once per death. A failed revalidation records the epoch in the
 * cell, and compiled code compares with it before calling, so the site takes
 * its slow path without calling again until the epoch moves.
 *
 * Revalidation does not allocate, run JS or throw. Cells live in
 * rt->aot_gconst (linear memory, so Snapshot/Restore keep them with the
 * code), Go allocates them while it reads feedback, and C clears them when
 * proto_epoch wraps (qjs_spec_cells_reset), so an old epoch value can never
 * match again.
 */

/* Clears every epoch cell: called when proto_epoch wraps. */
static void qjs_spec_cells_reset(JSRuntime *rt)
{
    QJSAOTGConstTable *t = rt->aot_gconst;
    if (!t)
        return;
    for (uint32_t i = 0; i < t->ecount && i < QJS_AOT_ECELL_CAP; i++) {
        t->ecells[i].epoch = 0;
        t->ecells[i].fail = 0;
    }
}

/* Called by QJS_UnbindAllAOT, which clears QJS_AOT_BC_TARGET. */
static void qjs_spec_targets_reset(JSRuntime *rt)
{
    if (rt->aot_gconst)
        ((QJSAOTGConstTable *)rt->aot_gconst)->target_gen++;
}

/* Called by free_function_bytecode for a bytecode with any aot_inlined flag. */
static void qjs_aot_bytecode_freed(JSRuntime *rt, JSFunctionBytecode *b)
{
    if ((b->aot_inlined & QJS_AOT_BC_TARGET) && rt->aot_gconst)
        ((QJSAOTGConstTable *)rt->aot_gconst)->target_gen++;
    qjs_bump_proto_epoch(rt);
}

/* Marks the bytecodes installed Tier 1.5 code inlines or calls directly. */
static void qjs_spec_mark_target(JSFunctionBytecode *b)
{
    b->aot_inlined |= QJS_AOT_BC_SPEC | QJS_AOT_BC_TARGET;
}

/* (H): looks atom up from recv exactly as qjs_rt_get_field_ic does when it
   fills a prototype IC entry: a data property, not own, found with every
   object passing qjs_ic_obj_allows_atom. */
static bool qjs_spec_proto_holder_valid(JSObject *recv, JSAtom atom,
                                        uint32_t holder, uint32_t slot_off,
                                        JSValue *pval)
{
    JSObject *p = recv;
    if (!qjs_ic_obj_allows_atom(p, atom))
        return false;
    for (;;) {
        JSProperty *pr;
        JSShapeProperty *prs = find_own_property(&pr, p, atom);
        if (prs) {
            if (p == recv || (prs->flags & JS_PROP_TMASK) != 0)
                return false;
            if ((uint32_t)(uintptr_t)p != holder ||
                (uint32_t)((uintptr_t)pr - (uintptr_t)p->prop) != slot_off)
                return false;
            *pval = pr->u.value;
            return true;
        }
        p = p->shape->proto;
        if (!p || !qjs_ic_obj_allows_atom(p, atom))
            return false;
    }
}

/* (F) for the live value fn. Pins it, charging the cell's budget. */
static bool qjs_spec_func_valid(QJSAOTEpochCell *c, JSValueConst fn,
                                JSValueConst expected_func, uint32_t callee_bc)
{
    if (JS_VALUE_GET_TAG(fn) != JS_TAG_OBJECT ||
        JS_VALUE_GET_TAG(expected_func) != JS_TAG_OBJECT ||
        JS_VALUE_GET_OBJ(fn) != JS_VALUE_GET_OBJ(expected_func))
        return false;
    JSObject *p = JS_VALUE_GET_OBJ(fn);
    if (p->class_id != JS_CLASS_BYTECODE_FUNCTION)
        return false;
    JSFunctionBytecode *b = p->u.func.function_bytecode;
    if (!b || (uint32_t)(uintptr_t)b != callee_bc ||
        !(b->aot_inlined & QJS_AOT_BC_TARGET))
        return false;
    if (!p->aot_pinned) {
        if ((b->aot_inlined & QJS_AOT_BC_CHURN) || c->budget == 0)
            return false;
        c->budget--;
        p->aot_pinned = 1;
    }
    return true;
}

/*
 * Revalidates the epoch cell at cell_addr of a Tier 1.5 site whose guard
 * found it stale. v is the receiver when holder != 0 (its shape_id already
 * compared equal), else the callee (already compared equal to
 * expected_func). The atom of (H) is read from the get_field / get_field2
 * instruction at pc of bc, so no atom is embedded in compiled code. callee_bc
 * is 0 for a site without (F). Returns 1, with cell.epoch = rt->proto_epoch,
 * if the site may use its fast path.
 */
QJS_AOT_EXPORT int32_t qjs_rt_spec_revalidate(JSContext *ctx, uint32_t cell_addr,
                                              JSValueConst v, uint32_t bc_ptr,
                                              uint32_t pc, uint32_t holder,
                                              uint32_t slot_off,
                                              JSValueConst expected_func,
                                              uint32_t callee_bc)
{
    JSRuntime *rt = ctx->rt;
    QJSAOTGConstTable *t = rt->aot_gconst;
    QJSAOTEpochCell *c = (QJSAOTEpochCell *)(uintptr_t)cell_addr;
    uint32_t epoch = rt->proto_epoch;

    if (unlikely(!t || !c || epoch == 0))
        return 0;
    if (c->fail == epoch || c->gen != t->target_gen) {
        t->reval_skip++;
        return 0;
    }

    JSValue fn = v;
    if (holder != 0) {
        const JSFunctionBytecode *b = (const JSFunctionBytecode *)(uintptr_t)bc_ptr;
        if (JS_VALUE_GET_TAG(v) != JS_TAG_OBJECT || !b ||
            pc + 5 > (uint32_t)b->byte_code_len ||
            (b->byte_code_buf[pc] != OP_get_field &&
             b->byte_code_buf[pc] != OP_get_field2))
            goto fail;
        JSAtom atom = get_u32(b->byte_code_buf + pc + 1);
        if (!qjs_spec_proto_holder_valid(JS_VALUE_GET_OBJ(v), atom, holder,
                                         slot_off, &fn))
            goto fail;
    }
    if (callee_bc != 0 && !qjs_spec_func_valid(c, fn, expected_func, callee_bc))
        goto fail;
    c->epoch = epoch;
    t->reval_ok++;
    return 1;
 fail:
    c->fail = epoch;
    t->reval_fail++;
    return 0;
}

/* Makes room for one more element in the fast array this_val, for an
   Array.prototype.push inlined by Tier 1.5 code that found it full. Growing
   the capacity is not observable. Returns 1 when there is room, 0 when
   this_val is not a fast array or the allocation failed (the exception is
   dropped: the caller then takes the generic push, which fails again and
   throws it). Runs no JS. */
QJS_AOT_EXPORT int32_t qjs_rt_arr_reserve(JSContext *ctx, JSValueConst this_val)
{
    if (JS_VALUE_GET_TAG(this_val) != JS_TAG_OBJECT)
        return 0;
    JSObject *p = JS_VALUE_GET_OBJ(this_val);
    if (p->class_id != JS_CLASS_ARRAY || !p->fast_array)
        return 0;
    uint32_t n = p->u.array.count;
    if (n < p->u.array.u1.size)
        return 1;
    if (n >= INT32_MAX)
        return 0;
    if (expand_fast_array(ctx, p, n + 1)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return 0;
    }
    return 1;
}

/* a % b of two numbers (OP_mod's float case), for Tier 1.5 code inlining a
   body that takes the remainder of a non-integer (RayTrace's wrapUp:
   t % 2.0). */
QJS_AOT_EXPORT double qjs_rt_fmod(double a, double b)
{
    return fmod(a, b);
}

/* Whether two JS_TAG_STRING values have the same contents, for Tier 1.5
   code inlining a body that compares strings of the same length that are
   not both atoms (esprima's Parser.match: a scanned punctuator against a
   literal). Reads only. */
QJS_AOT_EXPORT int32_t qjs_rt_str_eq(JSValueConst a, JSValueConst b)
{
    return js_string_eq(JS_VALUE_GET_STRING(a), JS_VALUE_GET_STRING(b));
}

/* a + b of two strings (flat or ropes), for Tier 1.5 code inlining a body
   that concatenates strings (buble's Chunk.toString: this.intro +
   this.content + this.outro). Does not consume a or b; returns the new
   string, or JS_UNINITIALIZED (the exception, a RangeError or an
   out-of-memory error, dropped) when a or b is not a string or the
   concatenation failed, and the caller takes the generic path, which
   fails again and throws. Runs no JS. */
QJS_AOT_EXPORT JSValue qjs_rt_str_concat(JSContext *ctx, JSValueConst a,
                                         JSValueConst b)
{
    if (!tag_is_string(JS_VALUE_GET_TAG(a)) ||
        !tag_is_string(JS_VALUE_GET_TAG(b)))
        return JS_UNINITIALIZED;
    JSValue r = JS_ConcatString(ctx, js_dup(a), js_dup(b));
    if (JS_IsException(r)) {
        JS_FreeValue(ctx, JS_GetException(ctx));
        return JS_UNINITIALIZED;
    }
    return r;
}

/* obj[key] for a flat 8-bit string key, for Tier 1.5 code inlining a body
   that reads a dictionary-like object (babel's Scope.getOwnBinding:
   `this.bindings[name]`). It answers only when the lookup is a walk of data
   properties: every object on the prototype chain is ordinary (not exotic,
   not a fast array) and the property, if found, is a plain data property.
   Otherwise it returns JS_UNINITIALIZED and the caller takes the generic
   path. A key that is not an atom yet names no property of an ordinary
   object. Never runs JS, allocates or throws. */
QJS_AOT_EXPORT JSValue qjs_rt_get_str_el(JSContext *ctx, JSValueConst obj,
                                         JSValueConst key)
{
    if (JS_VALUE_GET_TAG(obj) != JS_TAG_OBJECT ||
        JS_VALUE_GET_TAG(key) != JS_TAG_STRING)
        return JS_UNINITIALIZED;
    JSString *s = JS_VALUE_GET_STRING(key);
    JSAtom atom;
    uint32_t n;
    bool free_atom = false;
    if (is_num_string(&n, s) && n <= JS_ATOM_MAX_INT) {
        atom = __JS_AtomFromUInt32(n);
    } else {
        if (s->is_wide_char)
            return JS_UNINITIALIZED;
        atom = __JS_FindAtom(ctx->rt, (const char *)str8(s), s->len,
                             JS_ATOM_TYPE_STRING);
        free_atom = atom != JS_ATOM_NULL;
    }

    JSValue ret = JS_UNINITIALIZED;
    JSObject *p = JS_VALUE_GET_OBJ(obj);
    for (;;) {
        if (p->is_exotic || p->fast_array)
            break;
        if (atom != JS_ATOM_NULL) {
            JSProperty *pr;
            JSShapeProperty *prs = find_own_property(&pr, p, atom);
            if (prs) {
                if ((prs->flags & JS_PROP_TMASK) == JS_PROP_NORMAL)
                    ret = js_dup(pr->u.value);
                break;
            }
        }
        p = p->shape->proto;
        if (!p) {
            ret = JS_UNDEFINED;
            break;
        }
    }
    if (free_atom)
        JS_FreeAtom(ctx, atom);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_get_var(JSContext *ctx, JSAtom atom,
                                      int32_t undef_ok)
{
    return JS_GetGlobalVar(ctx, atom, undef_ok ? false : true);
}

QJS_AOT_EXPORT JSValue qjs_rt_get_var_ic(JSContext *ctx, JSAtom atom,
                                         int32_t undef_ok, uint32_t ic)
{
    JSObject *gv = JS_VALUE_GET_OBJ(ctx->global_var_obj);
    JSProperty *pr;
    JSShapeProperty *prs = find_own_property(&pr, gv, atom);
    if (prs) {
        if (unlikely(JS_IsUninitialized(pr->u.value)))
            return JS_ThrowReferenceErrorUninitialized(ctx, prs->atom);
        if (ic && likely((prs->flags & JS_PROP_TMASK) == 0)) {
            uint32_t gv_sid = gv->shape->shape_id;
            if (gv_sid != 0 && gv_sid != QJS_AOT_IC_MEGAMORPHIC) {
                QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                slot->e[0].shape_id = gv_sid;
                slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)gv->prop);
                slot->e[0].proto_epoch = 0;
                slot->e[0].holder_ptr = 1;
            }
        }
        return js_dup(pr->u.value);
    }

    JSObject *g = JS_VALUE_GET_OBJ(ctx->global_obj);
    prs = find_own_property(&pr, g, atom);
    if (prs && likely((prs->flags & JS_PROP_TMASK) == 0)) {
        if (ic && likely(!g->is_exotic)) {
            uint32_t gv_sid = gv->shape->shape_id;
            uint32_t g_sid = g->shape->shape_id;
            if (gv_sid != 0 && g_sid != 0 &&
                gv_sid != QJS_AOT_IC_MEGAMORPHIC &&
                g_sid != QJS_AOT_IC_MEGAMORPHIC) {
                QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                slot->e[0].shape_id = gv_sid;
                slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)g->prop);
                slot->e[0].proto_epoch = g_sid;
                slot->e[0].holder_ptr = 0;
            }
        }
        return js_dup(pr->u.value);
    }
    return JS_GetPropertyInternal(ctx, ctx->global_obj, atom,
                                  ctx->global_obj, undef_ok ? false : true);
}

/* Consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_var(JSContext *ctx, JSAtom atom, JSValue val,
                                      int32_t is_init)
{
    int ret = JS_SetGlobalVar(ctx, atom, val, is_init ? 1 : 0);
    return ret < 0 ? -1 : 0;
}

/* Consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_var_ic(JSContext *ctx, JSAtom atom,
                                         JSValue val, int32_t is_init,
                                         uint32_t ic)
{
    if (likely(!is_init)) {
        JSObject *gv = JS_VALUE_GET_OBJ(ctx->global_var_obj);
        JSProperty *pr;
        JSShapeProperty *prs = find_own_property(&pr, gv, atom);
        if (prs) {
            if (unlikely(JS_IsUninitialized(pr->u.value))) {
                JS_FreeValue(ctx, val);
                JS_ThrowReferenceErrorUninitialized(ctx, prs->atom);
                return -1;
            }
            if (unlikely(!(prs->flags & JS_PROP_WRITABLE))) {
                JS_FreeValue(ctx, val);
                return JS_ThrowTypeErrorReadOnly(ctx, JS_PROP_THROW, atom) < 0 ? -1 : 0;
            }
            if (ic && likely((prs->flags & (JS_PROP_TMASK | JS_PROP_LENGTH)) == 0)) {
                uint32_t gv_sid = gv->shape->shape_id;
                if (gv_sid != 0 && gv_sid != QJS_AOT_IC_MEGAMORPHIC) {
                    QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                    slot->e[0].shape_id = gv_sid;
                    slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)gv->prop);
                    slot->e[0].proto_epoch = 0;
                    slot->e[0].holder_ptr = 1;
                }
            }
            set_value(ctx, &pr->u.value, val);
            return 0;
        }
        JSObject *g = JS_VALUE_GET_OBJ(ctx->global_obj);
        prs = find_own_property(&pr, g, atom);
        if (prs && likely((prs->flags & (JS_PROP_TMASK | JS_PROP_WRITABLE |
                                         JS_PROP_LENGTH)) == JS_PROP_WRITABLE)) {
            if (ic && likely(!g->is_exotic)) {
                uint32_t gv_sid = gv->shape->shape_id;
                uint32_t g_sid = g->shape->shape_id;
                if (gv_sid != 0 && g_sid != 0 &&
                    gv_sid != QJS_AOT_IC_MEGAMORPHIC &&
                    g_sid != QJS_AOT_IC_MEGAMORPHIC) {
                    QJSAOTPropIC *slot = (QJSAOTPropIC *)(uintptr_t)ic;
                    slot->e[0].shape_id = gv_sid;
                    slot->e[0].slot_offset = (uint32_t)((uintptr_t)pr - (uintptr_t)g->prop);
                    slot->e[0].proto_epoch = g_sid;
                    slot->e[0].holder_ptr = 0;
                }
            }
            set_value(ctx, &pr->u.value, val);
            return 0;
        }
    }
    int ret = JS_SetGlobalVar(ctx, atom, val, is_init ? 1 : 0);
    return ret < 0 ? -1 : 0;
}

QJS_AOT_EXPORT int32_t qjs_rt_define_var(JSContext *ctx, JSAtom atom,
                                         int32_t flags, int32_t check_only)
{
    int ret = check_only ? JS_CheckDefineGlobalVar(ctx, atom, flags)
                         : JS_DefineGlobalVar(ctx, atom, flags);
    return ret < 0 ? -1 : 0;
}

/* Consumes val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_func(JSContext *ctx, JSAtom atom,
                                          JSValue val, int32_t flags)
{
    int ret = JS_DefineGlobalFunction(ctx, atom, val, flags);
    JS_FreeValue(ctx, val);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj and prop. */
QJS_AOT_EXPORT JSValue qjs_rt_get_ref_value(JSContext *ctx, JSValueConst obj,
                                            JSValueConst prop)
{
    if (unlikely(JS_IsUndefined(obj))) {
        JSAtom atom = JS_ValueToAtom(ctx, prop);
        if (atom != JS_ATOM_NULL) {
            JS_ThrowReferenceErrorNotDefined(ctx, atom);
            JS_FreeAtom(ctx, atom);
        }
        return JS_EXCEPTION;
    }
    return JS_GetPropertyValue(ctx, obj, js_dup(prop));
}

/* Consumes obj, prop, val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_ref_value(JSContext *ctx, JSValue obj,
                                            JSValue prop, JSValue val)
{
    int flags = JS_PROP_THROW_STRICT;
    if (unlikely(JS_IsUndefined(obj))) {
        if (is_strict_mode(ctx)) {
            JSAtom atom = JS_ValueToAtom(ctx, prop);
            if (atom != JS_ATOM_NULL) {
                JS_ThrowReferenceErrorNotDefined(ctx, atom);
                JS_FreeAtom(ctx, atom);
            }
            JS_FreeValue(ctx, prop);
            JS_FreeValue(ctx, val);
            return -1;
        }
        obj = js_dup(ctx->global_obj);
    } else if (is_strict_mode(ctx)) {
        flags |= JS_PROP_NO_ADD;
    }
    int ret = JS_SetPropertyValue(ctx, obj, prop, val, flags);
    JS_FreeValue(ctx, obj);
    return ret < 0 ? -1 : 0;
}

QJS_AOT_EXPORT JSValue qjs_rt_make_var_ref(JSContext *ctx, JSAtom atom,
                                           uint32_t out_prop)
{
    JSValue sp[2] = { JS_UNDEFINED, JS_UNDEFINED };
    if (JS_GetGlobalVarRef(ctx, atom, sp) < 0)
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_prop = sp[1];
    return sp[0];
}

QJS_AOT_EXPORT JSValue qjs_rt_make_local_ref(JSContext *ctx, int32_t kind,
                                             JSAtom atom, int32_t idx,
                                             uint32_t out_prop)
{
    JSRuntime *rt = ctx->rt;
    JSStackFrame *sf = rt->current_stack_frame;
    if (unlikely(!sf))
        return JS_ThrowInternalError(ctx, "missing stack frame for local ref");
    JSObject *fn_obj = JS_VALUE_GET_OBJ(sf->cur_func);
    JSVarRef *var_ref;

    JSValue obj = JS_NewObjectProto(ctx, JS_NULL);
    if (unlikely(JS_IsException(obj)))
        return JS_EXCEPTION;

    if (kind == 2) {
        var_ref = fn_obj->u.func.var_refs[idx];
        JS_REF_COUNT_INC(var_ref);
    } else {
        var_ref = get_var_ref(ctx, sf, idx, kind == 1);
        if (unlikely(!var_ref)) {
            JS_FreeValue(ctx, obj);
            return JS_EXCEPTION;
        }
    }

    JSProperty *pr = add_property(ctx, JS_VALUE_GET_OBJ(obj), atom,
                                  JS_PROP_WRITABLE | JS_PROP_VARREF);
    if (unlikely(!pr)) {
        free_var_ref(rt, var_ref);
        JS_FreeValue(ctx, obj);
        return JS_EXCEPTION;
    }
    pr->u.var_ref = var_ref;

    JSValue prop = JS_AtomToValue(ctx, atom);
    if (unlikely(JS_IsException(prop))) {
        JS_FreeValue(ctx, obj);
        return JS_EXCEPTION;
    }
    *(JSValue *)(uintptr_t)out_prop = prop;
    return obj;
}

/* Objects / Classes / Literals */

static inline JSValue qjs_new_plain_object_from_shape(JSContext *ctx, JSShape *sh);

QJS_AOT_EXPORT JSValue qjs_rt_new_object(JSContext *ctx)
{
    JSObject *proto = object_or_null(ctx->class_proto[JS_CLASS_OBJECT]);
    JSShape *sh = find_hashed_shape_proto(ctx->rt, proto);
    if (likely(sh != NULL)) {
        js_dup_shape(sh);
        return qjs_new_plain_object_from_shape(ctx, sh);
    }
    return JS_NewObject(ctx);
}

/* A plain object whose prototype is proto (borrowed), with the shape a
   constructor gives `this` before its body runs: materializes a
   scalar-replaced object without running its constructor again. */
QJS_AOT_EXPORT JSValue qjs_rt_new_object_proto(JSContext *ctx, JSValueConst proto)
{
    if (likely(JS_VALUE_GET_TAG(proto) == JS_TAG_OBJECT)) {
        JSShape *sh = find_hashed_shape_proto(ctx->rt, JS_VALUE_GET_OBJ(proto));
        if (likely(sh != NULL)) {
            js_dup_shape(sh);
            return qjs_new_plain_object_from_shape(ctx, sh);
        }
    }
    return JS_NewObjectProto(ctx, proto);
}

QJS_AOT_EXPORT JSValue qjs_rt_new_array(JSContext *ctx)
{
    return JS_NewArray(ctx);
}

/* Consumes argv[0..argc-1] on both ok and error. */
QJS_AOT_EXPORT JSValue qjs_rt_array_from(JSContext *ctx, int32_t argc,
                                         const JSValue *argv)
{
    return JS_NewArrayFrom(ctx, argc, argv);
}

QJS_AOT_EXPORT JSValue qjs_rt_atom_to_value(JSContext *ctx, JSAtom atom)
{
    return JS_AtomToValue(ctx, atom);
}

QJS_AOT_EXPORT JSValue qjs_rt_private_symbol(JSContext *ctx, JSAtom atom)
{
    return JS_NewSymbolFromAtom(ctx, atom, JS_ATOM_TYPE_PRIVATE);
}

/* Borrows this_val. */
QJS_AOT_EXPORT JSValue qjs_rt_push_this(JSContext *ctx, JSValueConst this_val)
{
    if (!is_strict_mode(ctx)) {
        uint32_t tag = JS_VALUE_GET_TAG(this_val);
        if (likely(tag == JS_TAG_OBJECT))
            return js_dup(this_val);
        if (tag == JS_TAG_NULL || tag == JS_TAG_UNDEFINED)
            return js_dup(ctx->global_obj);
        return JS_ToObject(ctx, this_val);
    }
    return js_dup(this_val);
}

/* Borrows argv. */
QJS_AOT_EXPORT JSValue qjs_rt_special_object(JSContext *ctx, int32_t kind,
                                             int32_t argc,
                                             JSValueConst *argv)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    JSObject *p = sf ? JS_VALUE_GET_OBJ(sf->cur_func) : NULL;
    JSFunctionBytecode *b = p ? p->u.func.function_bytecode : NULL;

    switch (kind) {
    case OP_SPECIAL_OBJECT_ARGUMENTS:
        return js_build_arguments(ctx, argc, argv);
    case OP_SPECIAL_OBJECT_MAPPED_ARGUMENTS:
        if (unlikely(!sf || !b))
            return JS_ThrowInternalError(ctx, "missing frame for mapped arguments");
        return js_build_mapped_arguments(ctx, argc, argv, sf,
                                         min_int(argc, b->arg_count));
    case OP_SPECIAL_OBJECT_THIS_FUNC:
        return sf ? js_dup(sf->cur_func) : JS_UNDEFINED;
    case OP_SPECIAL_OBJECT_NEW_TARGET:
        return js_dup(ctx->rt->aot_cur_new_target);
    case OP_SPECIAL_OBJECT_HOME_OBJECT:
        {
            JSObject *p1 = p ? p->u.func.home_object : NULL;
            if (unlikely(!p1))
                return JS_UNDEFINED;
            return js_dup(JS_MKPTR(JS_TAG_OBJECT, p1));
        }
    case OP_SPECIAL_OBJECT_VAR_OBJECT:
        return JS_NewObjectProto(ctx, JS_NULL);
    case OP_SPECIAL_OBJECT_IMPORT_META:
        return js_import_meta(ctx);
    case OP_SPECIAL_OBJECT_NULL_PROTO:
        return JS_NewObjectProtoClass(ctx, JS_NULL, JS_CLASS_OBJECT);
    default:
        return JS_ThrowInternalError(ctx, "invalid special_object kind %d", kind);
    }
}

/* Borrows argv. */
QJS_AOT_EXPORT JSValue qjs_rt_rest(JSContext *ctx, int32_t first,
                                   int32_t argc, JSValueConst *argv)
{
    int i = min_int(first, argc);
    int n = argc - i;
    return js_create_array(ctx, n, n > 0 ? &argv[i] : NULL);
}

/* Consumes pat and bc. */
QJS_AOT_EXPORT JSValue qjs_rt_regexp(JSContext *ctx, JSValue pat, JSValue bc)
{
    return js_regexp_constructor_internal(ctx, JS_UNDEFINED, pat, bc);
}

/* Borrows obj. */
QJS_AOT_EXPORT int32_t qjs_rt_set_name(JSContext *ctx, JSValueConst obj,
                                       JSAtom atom)
{
    int ret = JS_DefineObjectName(ctx, obj, atom, JS_PROP_CONFIGURABLE);
    return ret < 0 ? -1 : 0;
}

/* Borrows key and obj. */
QJS_AOT_EXPORT int32_t qjs_rt_set_name_computed(JSContext *ctx,
                                                JSValueConst key,
                                                JSValueConst obj)
{
    int ret = JS_DefineObjectNameComputed(ctx, obj, key, JS_PROP_CONFIGURABLE);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes proto. */
QJS_AOT_EXPORT int32_t qjs_rt_set_proto(JSContext *ctx, JSValueConst obj,
                                        JSValue proto)
{
    int ret = 0;
    if (JS_IsObject(proto) || JS_IsNull(proto))
        ret = JS_SetPrototypeInternal(ctx, obj, proto, true);
    JS_FreeValue(ctx, proto);
    return ret < 0 ? -1 : 0;
}

/* Borrows home and fn. */
QJS_AOT_EXPORT void qjs_rt_set_home_object(JSContext *ctx, JSValueConst home,
                                           JSValueConst fn)
{
    js_method_set_home_object(ctx, unsafe_unconst(fn), unsafe_unconst(home));
}

static int32_t qjs_rt_define_method_impl(JSContext *ctx, JSValueConst obj,
                                         JSAtom atom, JSValue fn,
                                         int32_t op_flags)
{
    int flags = JS_PROP_HAS_CONFIGURABLE | JS_PROP_CONFIGURABLE |
                JS_PROP_HAS_ENUMERABLE | JS_PROP_THROW;
    if (op_flags & OP_DEFINE_METHOD_ENUMERABLE)
        flags |= JS_PROP_ENUMERABLE;
    op_flags &= 3;

    JSValue value = JS_UNDEFINED;
    JSValue getter = JS_UNDEFINED;
    JSValue setter = JS_UNDEFINED;
    if (op_flags == OP_DEFINE_METHOD_METHOD) {
        value = fn;
        flags |= JS_PROP_HAS_VALUE | JS_PROP_HAS_WRITABLE | JS_PROP_WRITABLE;
    } else if (op_flags == OP_DEFINE_METHOD_GETTER) {
        getter = fn;
        flags |= JS_PROP_HAS_GET;
    } else {
        setter = fn;
        flags |= JS_PROP_HAS_SET;
    }

    int ret = js_method_set_properties(ctx, fn, atom, flags, unsafe_unconst(obj));
    if (ret >= 0) {
        ret = JS_DefineProperty(ctx, obj, atom, value, getter, setter, flags);
    }
    JS_FreeValue(ctx, fn);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes fn. */
QJS_AOT_EXPORT int32_t qjs_rt_define_method(JSContext *ctx, JSValueConst obj,
                                            JSAtom atom, JSValue fn,
                                            int32_t op_flags)
{
    return qjs_rt_define_method_impl(ctx, obj, atom, fn, op_flags);
}

/* Borrows obj, consumes key and fn. */
QJS_AOT_EXPORT int32_t qjs_rt_define_method_computed(JSContext *ctx,
                                                     JSValueConst obj,
                                                     JSValue key, JSValue fn,
                                                     int32_t op_flags)
{
    JSAtom atom = JS_ValueToAtom(ctx, key);
    JS_FreeValue(ctx, key);
    if (unlikely(atom == JS_ATOM_NULL)) {
        JS_FreeValue(ctx, fn);
        return -1;
    }
    int32_t ret = qjs_rt_define_method_impl(ctx, obj, atom, fn, op_flags);
    JS_FreeAtom(ctx, atom);
    return ret;
}

/* sp_buf = [arr, pos, enumobj]; updates sp_buf[1], consumes sp_buf[2] on ok & err. */
QJS_AOT_EXPORT int32_t qjs_rt_append(JSContext *ctx, JSValue *sp_buf)
{
    int ret = js_append_enumerate(ctx, sp_buf + 3);
    JS_FreeValue(ctx, sp_buf[2]);
    sp_buf[2] = JS_UNDEFINED;
    return ret < 0 ? -1 : 0;
}

/* Borrows target, src, excl. */
QJS_AOT_EXPORT int32_t qjs_rt_copy_data_properties(JSContext *ctx,
                                                   JSValueConst target,
                                                   JSValueConst src,
                                                   JSValueConst excl)
{
    int ret = JS_CopyDataProperties(ctx, unsafe_unconst(target),
                                    unsafe_unconst(src),
                                    unsafe_unconst(excl), false);
    return ret < 0 ? -1 : 0;
}

/*
 * sp_buf = [name?, parent, bfunc]; runs js_op_define_class at
 * sp_buf + (is_computed ? 3 : 2), leaving [name?, ctor, proto].
 * On error parent & bfunc are freed, name is untouched.
 */
QJS_AOT_EXPORT int32_t qjs_rt_define_class(JSContext *ctx, JSValue *sp_buf,
                                           JSAtom atom, int32_t flags,
                                           int32_t is_computed)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    JSObject *p = sf ? JS_VALUE_GET_OBJ(sf->cur_func) : NULL;
    JSVarRef **cur_var_refs = p ? p->u.func.var_refs : NULL;
    JSValue *sp = sp_buf + (is_computed ? 3 : 2);
    int ret = js_op_define_class(ctx, sp, atom, flags, cur_var_refs, sf,
                                 is_computed != 0);
    return ret < 0 ? -1 : 0;
}

/* Consumes val. */
QJS_AOT_EXPORT JSValue qjs_rt_get_super(JSContext *ctx, JSValue val)
{
    JSValue proto = JS_GetPrototype(ctx, val);
    JS_FreeValue(ctx, val);
    return proto;
}

/* Consumes this_v, obj, key. */
QJS_AOT_EXPORT JSValue qjs_rt_get_super_value(JSContext *ctx, JSValue this_v,
                                              JSValue obj, JSValue key)
{
    JSAtom atom = JS_ValueToAtom(ctx, key);
    JSValue val = JS_EXCEPTION;
    if (likely(atom != JS_ATOM_NULL)) {
        val = JS_GetPropertyInternal(ctx, obj, atom, this_v, false);
        JS_FreeAtom(ctx, atom);
    }
    JS_FreeValue(ctx, key);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, this_v);
    return val;
}

/* Consumes this_v, obj, key, val. */
QJS_AOT_EXPORT int32_t qjs_rt_put_super_value(JSContext *ctx, JSValue this_v,
                                              JSValue obj, JSValue key,
                                              JSValue val)
{
    if (JS_VALUE_GET_TAG(obj) != JS_TAG_OBJECT) {
        JS_ThrowTypeErrorNotAnObject(ctx);
        JS_FreeValue(ctx, this_v);
        JS_FreeValue(ctx, obj);
        JS_FreeValue(ctx, key);
        JS_FreeValue(ctx, val);
        return -1;
    }
    JSAtom atom = JS_ValueToAtom(ctx, key);
    if (unlikely(atom == JS_ATOM_NULL)) {
        JS_FreeValue(ctx, this_v);
        JS_FreeValue(ctx, obj);
        JS_FreeValue(ctx, key);
        JS_FreeValue(ctx, val);
        return -1;
    }
    int ret = JS_SetPropertyInternal2(ctx, obj, atom, val, this_v,
                                      JS_PROP_THROW_STRICT);
    JS_FreeAtom(ctx, atom);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, key);
    return ret < 0 ? -1 : 0;
}

/* Consumes obj and sym. */
QJS_AOT_EXPORT JSValue qjs_rt_get_private_field(JSContext *ctx, JSValue obj,
                                                JSValue sym)
{
    JSValue val = JS_GetPrivateField(ctx, obj, sym);
    JS_FreeValue(ctx, sym);
    JS_FreeValue(ctx, obj);
    return val;
}

/* Consumes obj, val, sym (note arg order: obj, val, sym). */
QJS_AOT_EXPORT int32_t qjs_rt_put_private_field(JSContext *ctx, JSValue obj,
                                                JSValue val, JSValue sym)
{
    int ret = JS_SetPrivateField(ctx, obj, sym, val);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, sym);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj, consumes sym and val. */
QJS_AOT_EXPORT int32_t qjs_rt_define_private_field(JSContext *ctx,
                                                   JSValueConst obj,
                                                   JSValue sym, JSValue val)
{
    int ret = JS_DefinePrivateField(ctx, obj, sym, val);
    JS_FreeValue(ctx, sym);
    return ret < 0 ? -1 : 0;
}

/* Borrows obj and brand; returns 0 ok or -1 throwing TypeError. */
QJS_AOT_EXPORT int32_t qjs_rt_check_brand(JSContext *ctx, JSValueConst obj,
                                          JSValueConst brand)
{
    int ret = JS_CheckBrand(ctx, obj, brand);
    if (ret < 0)
        return -1;
    if (!ret) {
        JS_ThrowTypeError(ctx, "invalid brand on object");
        return -1;
    }
    return 0;
}

/* Consumes obj and brand. */
QJS_AOT_EXPORT int32_t qjs_rt_add_brand(JSContext *ctx, JSValue obj,
                                        JSValue brand)
{
    int ret = JS_AddBrand(ctx, obj, brand);
    JS_FreeValue(ctx, obj);
    JS_FreeValue(ctx, brand);
    return ret < 0 ? -1 : 0;
}

/* Borrows func_obj and argv; uses rt->aot_cur_new_target. */
QJS_AOT_EXPORT JSValue qjs_rt_init_ctor(JSContext *ctx, JSValueConst func_obj,
                                        int32_t argc, JSValueConst *argv)
{
    JSValue nt = ctx->rt->aot_cur_new_target;
    if (JS_IsUndefined(nt)) {
        JS_ThrowTypeError(ctx, "class constructors must be invoked with 'new'");
        return JS_EXCEPTION;
    }
    JSValue super = JS_GetPrototype(ctx, func_obj);
    if (JS_IsException(super))
        return JS_EXCEPTION;
    JSValue ret = JS_CallConstructor2(ctx, super, nt, argc, argv);
    JS_FreeValue(ctx, super);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_get_new_target(JSContext *ctx)
{
    return js_dup(ctx->rt->aot_cur_new_target);
}

/* Closures / VarRefs */

QJS_AOT_EXPORT JSValue qjs_rt_fclosure(JSContext *ctx, uint32_t cpool_idx)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    if (unlikely(!sf))
        return JS_ThrowInternalError(ctx, "missing stack frame for fclosure");
    JSObject *p = JS_VALUE_GET_OBJ(sf->cur_func);
    JSFunctionBytecode *b = p->u.func.function_bytecode;
    if (unlikely(!b || cpool_idx >= (uint32_t)b->cpool_count))
        return JS_ThrowInternalError(ctx, "fclosure cpool index out of bounds");
    JSValue bfunc = js_dup(b->cpool[cpool_idx]);
    return js_closure(ctx, bfunc, p->u.func.var_refs, sf);
}

/* Consumes init_val; stores detached JSVarRef in sf->var_refs[var_ref_idx]. */
QJS_AOT_EXPORT uint32_t qjs_rt_new_var_ref(JSContext *ctx, uint32_t var_ref_idx,
                                           JSValue init_val)
{
    JSStackFrame *sf = ctx->rt->current_stack_frame;
    if (unlikely(!sf || !sf->var_refs || var_ref_idx >= sf->var_ref_count)) {
        JS_FreeValue(ctx, init_val);
        JS_ThrowInternalError(ctx, "invalid var_ref_idx %u", var_ref_idx);
        return 0;
    }
    JSVarRef *vr = js_create_var_ref(ctx, true);
    if (unlikely(!vr)) {
        JS_FreeValue(ctx, init_val);
        return 0;
    }
    vr->value = init_val;
    if (unlikely(sf->var_refs[var_ref_idx] != NULL))
        free_var_ref(ctx->rt, sf->var_refs[var_ref_idx]);
    sf->var_refs[var_ref_idx] = vr;
    return (uint32_t)(uintptr_t)vr;
}

/* Clones old->value into fresh detached JSVarRef and releases old from frame. */
QJS_AOT_EXPORT uint32_t qjs_rt_close_loc(JSContext *ctx, uint32_t var_ref_idx)
{
    JSRuntime *rt = ctx->rt;
    JSStackFrame *sf = rt->current_stack_frame;
    if (unlikely(!sf || !sf->var_refs || var_ref_idx >= sf->var_ref_count)) {
        JS_ThrowInternalError(ctx, "invalid var_ref_idx %u", var_ref_idx);
        return 0;
    }
    JSVarRef *old = sf->var_refs[var_ref_idx];
    JSVarRef *vr = js_create_var_ref(ctx, true);
    if (unlikely(!vr))
        return 0;
    if (old) {
        vr->value = js_dup(old->value);
        free_var_ref(rt, old);
    }
    sf->var_refs[var_ref_idx] = vr;
    return (uint32_t)(uintptr_t)vr;
}

/* Cold exception helper for direct AOT->AOT call_indirect frames. */
QJS_AOT_EXPORT void qjs_rt_on_call_exception(JSContext *ctx)
{
    JSRuntime *rt = ctx->rt;
    if (needs_backtrace(rt->current_exception) ||
        JS_IsUndefined(ctx->error_back_trace)) {
        build_backtrace(ctx, rt->current_exception, JS_UNDEFINED,
                        NULL, 0, 0, 0);
    }
}

/* Calls (all JSValue inputs and argv elements consumed) */

QJS_AOT_EXPORT JSValue qjs_rt_call0(JSContext *ctx, JSValue fn, JSValue this_v)
{
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 0, NULL, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_call1(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue a0)
{
    JSValue argv[1] = { a0 };
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 1,
                                  (JSValueConst *)argv, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, argv[0]);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_call2(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue a0, JSValue a1)
{
    JSValue argv[2] = { a0, a1 };
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 2,
                                  (JSValueConst *)argv, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, argv[0]);
    JS_FreeValue(ctx, argv[1]);
    return ret;
}

QJS_AOT_EXPORT JSValue qjs_rt_call3(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue a0, JSValue a1, JSValue a2)
{
    JSValue argv[3] = { a0, a1, a2 };
    JSValue ret = JS_CallInternal(ctx, fn, this_v, JS_UNDEFINED, 3,
                                  (JSValueConst *)argv, 0);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, argv[0]);
    JS_FreeValue(ctx, argv[1]);
    JS_FreeValue(ctx, argv[2]);
    return ret;
}


QJS_AOT_EXPORT JSValue qjs_rt_apply(JSContext *ctx, JSValue fn, JSValue this_v,
                                    JSValue args_obj, int32_t magic)
{
    JSValueConst args[2] = { this_v, args_obj };
    JSValue ret = js_function_apply(ctx, fn, 2, args, magic);
    JS_FreeValue(ctx, fn);
    JS_FreeValue(ctx, this_v);
    JS_FreeValue(ctx, args_obj);
    return ret;
}

/* Iterators */

/* Consumes obj. */
QJS_AOT_EXPORT JSValue qjs_rt_for_in_start(JSContext *ctx, JSValue obj)
{
    return build_for_in_iterator(ctx, obj);
}

/* Borrows iter; writes JS_TRUE/JS_FALSE to *out_done. */
QJS_AOT_EXPORT JSValue qjs_rt_for_in_next(JSContext *ctx, JSValueConst iter,
                                          uint32_t out_done)
{
    JSValue sp[3] = { unsafe_unconst(iter), JS_UNDEFINED, JS_UNDEFINED };
    if (js_for_in_next(ctx, sp + 1) < 0)
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_done = sp[2];
    return sp[1];
}

/* Consumes iterable; writes owned next method to *out_next. */
QJS_AOT_EXPORT JSValue qjs_rt_for_of_start(JSContext *ctx, JSValue iterable,
                                           uint32_t out_next)
{
    JSValue iter = JS_GetIterator(ctx, iterable, false);
    JS_FreeValue(ctx, iterable);
    if (JS_IsException(iter))
        return JS_EXCEPTION;
    JSValue next = JS_GetProperty(ctx, iter, JS_ATOM_next);
    if (JS_IsException(next)) {
        JS_FreeValue(ctx, iter);
        return JS_EXCEPTION;
    }
    *(JSValue *)(uintptr_t)out_next = next;
    return iter;
}

/* sp_buf = [iter, next, catch_off]; updates sp_buf[0] even on error. */
QJS_AOT_EXPORT JSValue qjs_rt_for_of_next(JSContext *ctx, JSValue *sp_buf,
                                          uint32_t out_done)
{
    JSValue value = JS_UNDEFINED;
    int done = 1;

    if (likely(!JS_IsUndefined(sp_buf[0]))) {
        value = JS_IteratorNext(ctx, sp_buf[0], sp_buf[1], 0, NULL, &done);
        if (JS_IsException(value))
            done = -1;
        if (done) {
            JS_FreeValue(ctx, sp_buf[0]);
            sp_buf[0] = JS_UNDEFINED;
            if (done < 0)
                return JS_EXCEPTION;
            JS_FreeValue(ctx, value);
            value = JS_UNDEFINED;
        }
    }
    *(JSValue *)(uintptr_t)out_done = js_bool(done);
    return value;
}

/* Consumes res; writes js_bool(done) to *out_done. */
QJS_AOT_EXPORT JSValue qjs_rt_iterator_get_value_done(JSContext *ctx,
                                                      JSValue res,
                                                      uint32_t out_done)
{
    if (!JS_IsObject(res)) {
        JS_FreeValue(ctx, res);
        JS_ThrowTypeError(ctx, "iterator must return an object");
        return JS_EXCEPTION;
    }
    int done = 0;
    JSValue value = JS_IteratorGetCompleteValue(ctx, res, &done);
    JS_FreeValue(ctx, res);
    if (JS_IsException(value))
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_done = js_bool(done);
    return value;
}

/* Consumes iter. */
QJS_AOT_EXPORT int32_t qjs_rt_iterator_close(JSContext *ctx, JSValue iter,
                                             int32_t is_throw)
{
    int ret = 0;
    if (!JS_IsUndefined(iter)) {
        if (!(is_throw && JS_IsUncatchableError(ctx->rt->current_exception))) {
            ret = JS_IteratorClose(ctx, iter, is_throw != 0);
        }
    }
    JS_FreeValue(ctx, iter);
    return ret < 0 ? -1 : 0;
}

/* Borrows iter, consumes val; writes js_bool(ret_flag) to *out_ret. */
QJS_AOT_EXPORT JSValue qjs_rt_iterator_call(JSContext *ctx, JSValueConst iter,
                                            JSValue val, int32_t flags,
                                            uint32_t out_ret)
{
    JSValue method = JS_GetProperty(ctx, iter, (flags & 1) ? JS_ATOM_throw
                                                           : JS_ATOM_return);
    if (JS_IsException(method)) {
        JS_FreeValue(ctx, val);
        return JS_EXCEPTION;
    }
    if (JS_IsUndefined(method) || JS_IsNull(method)) {
        *(JSValue *)(uintptr_t)out_ret = JS_TRUE;
        return val;
    }
    JSValue ret;
    if (flags & 2) {
        ret = JS_CallFree(ctx, method, iter, 0, NULL);
    } else {
        JSValueConst arg = val;
        ret = JS_CallFree(ctx, method, iter, 1, &arg);
    }
    JS_FreeValue(ctx, val);
    if (JS_IsException(ret))
        return JS_EXCEPTION;
    *(JSValue *)(uintptr_t)out_ret = JS_FALSE;
    return ret;
}

