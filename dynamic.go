package qngg

import (
	"context"
	"errors"
)

// DynamicObject lets Go code back a JavaScript object with dynamic property
// interception (similar to a JavaScript Proxy). Create a JavaScript object from
// it with Runtime.NewDynamicObject.
//
// Get returning nil exposes JavaScript undefined (return rt.NewNull() for JS
// null). Set receives the converted Go value (from Value.Export) and returns
// whether the assignment succeeded.
type DynamicObject interface {
	Get(key string) any
	Set(key string, val any) bool
	Has(key string) bool
	Delete(key string) bool
	Keys() []string
}

// PropertyDescriptor describes a property defined via Value.DefineProperty,
// matching ECMAScript Object.defineProperty semantics.
//
// If Getter or Setter is non-nil, an accessor property is defined and Value and
// Writable are ignored (as required by JavaScript). Otherwise, a data property
// is defined with Value and Writable. Omitted boolean flags default to false,
// matching Object.defineProperty.
type PropertyDescriptor struct {
	Value        any
	Getter       Function
	Setter       Function
	Writable     bool
	Enumerable   bool
	Configurable bool
}

// NewDynamicObject wraps d in a JavaScript Proxy whose get, set, has,
// deleteProperty, ownKeys, and getOwnPropertyDescriptor traps delegate to d.
// Standard operations such as property access, assignment, `in`, `delete`,
// `Object.keys`, `for..in`, `JSON.stringify`, and object spread work naturally.
func (r *Runtime) NewDynamicObject(d DynamicObject) (*Value, error) {
	if r == nil || r.closed {
		return nil, ErrRuntimeClosed
	}

	if d == nil {
		return nil, errors.New("dynamic object is nil")
	}

	getFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		val := d.Get(call.Arg(0).String())
		if val == nil {
			return call.Runtime().NewUndefined(), nil
		}

		return call.Runtime().ToValue(val)
	})
	defer getFn.Free()

	setFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		goVal, err := call.Arg(1).Export()
		if err != nil {
			return nil, err
		}

		return call.Runtime().NewBool(d.Set(call.Arg(0).String(), goVal)), nil
	})
	defer setFn.Free()

	hasFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		return call.Runtime().NewBool(d.Has(call.Arg(0).String())), nil
	})
	defer hasFn.Free()

	delFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		return call.Runtime().NewBool(d.Delete(call.Arg(0).String())), nil
	})
	defer delFn.Free()

	keysFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		keys := d.Keys()
		if keys == nil {
			return call.Runtime().NewArray(), nil
		}

		return call.Runtime().ToValue(keys)
	})
	defer keysFn.Free()

	factory, err := r.evalInternal("<qngg:dynamic>", `(getFn, setFn, hasFn, delFn, keysFn) => new Proxy({}, {
		get(target, prop, receiver) {
			if (typeof prop !== "string") return Reflect.get(target, prop, receiver);
			return getFn(prop);
		},
		set(target, prop, value, receiver) {
			if (typeof prop !== "string") return Reflect.set(target, prop, value, receiver);
			return setFn(prop, value);
		},
		has(target, prop) {
			if (typeof prop !== "string") return Reflect.has(target, prop);
			return hasFn(prop);
		},
		deleteProperty(target, prop) {
			if (typeof prop !== "string") return Reflect.deleteProperty(target, prop);
			return delFn(prop);
		},
		ownKeys() {
			return keysFn();
		},
		getOwnPropertyDescriptor(target, prop) {
			if (typeof prop !== "string" || !hasFn(prop)) return undefined;
			return { enumerable: true, configurable: true, writable: true, value: getFn(prop) };
		},
	})`)
	if err != nil {
		return nil, err
	}
	defer factory.Free()

	return factory.Call(context.Background(), nil, getFn, setFn, hasFn, delFn, keysFn)
}

// DefineProperty defines or modifies an own property on v using
// Object.defineProperty semantics.
func (v *Value) DefineProperty(name string, desc PropertyDescriptor) error {
	if err := v.check(); err != nil {
		return err
	}

	rt := v.rt

	jsDesc := rt.NewObject()
	defer jsDesc.Free()

	if err := jsDesc.Set("enumerable", desc.Enumerable); err != nil {
		return err
	}

	if err := jsDesc.Set("configurable", desc.Configurable); err != nil {
		return err
	}

	if desc.Getter != nil || desc.Setter != nil {
		if desc.Getter != nil {
			getter := rt.NewFunction(desc.Getter)
			defer getter.Free()

			if err := jsDesc.Set("get", getter); err != nil {
				return err
			}
		}

		if desc.Setter != nil {
			setter := rt.NewFunction(desc.Setter)
			defer setter.Free()

			if err := jsDesc.Set("set", setter); err != nil {
				return err
			}
		}
	} else {
		if err := jsDesc.Set("writable", desc.Writable); err != nil {
			return err
		}

		val := desc.Value
		if val == nil {
			undef := rt.NewUndefined()
			defer undef.Free()

			if err := jsDesc.Set("value", undef); err != nil {
				return err
			}
		} else if err := jsDesc.Set("value", val); err != nil {
			return err
		}
	}

	objCtor, err := rt.Get("Object")
	if err != nil {
		return err
	}
	defer objCtor.Free()

	res, err := objCtor.Invoke(context.Background(), "defineProperty", v, name, jsDesc)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

// Equals reports whether v == other using JavaScript abstract equality.
func (v *Value) Equals(other *Value) (bool, error) {
	if err := checkAll(v, other); err != nil {
		return false, err
	}

	fn, err := v.rt.evalInternal("<qngg:eq>", `(a, b) => a == b`)
	if err != nil {
		return false, err
	}
	defer fn.Free()

	return fn.CallAs[bool](context.Background(), nil, v, other)
}

// StrictEquals reports whether v === other using JavaScript strict equality.
func (v *Value) StrictEquals(other *Value) (bool, error) {
	if err := checkAll(v, other); err != nil {
		return false, err
	}

	fn, err := v.rt.evalInternal("<qngg:seq>", `(a, b) => a === b`)
	if err != nil {
		return false, err
	}
	defer fn.Free()

	return fn.CallAs[bool](context.Background(), nil, v, other)
}

// InstanceOf reports whether v instanceof ctor.
func (v *Value) InstanceOf(ctor *Value) (bool, error) {
	if err := checkAll(v, ctor); err != nil {
		return false, err
	}

	fn, err := v.rt.evalInternal("<qngg:instanceof>", `(a, b) => a instanceof b`)
	if err != nil {
		return false, err
	}
	defer fn.Free()

	return fn.CallAs[bool](context.Background(), nil, v, ctor)
}

// Prototype returns the prototype of v (like Object.getPrototypeOf(v)).
func (v *Value) Prototype() (*Value, error) {
	if err := v.check(); err != nil {
		return nil, err
	}

	objCtor, err := v.rt.Get("Object")
	if err != nil {
		return nil, err
	}
	defer objCtor.Free()

	return objCtor.Invoke(context.Background(), "getPrototypeOf", v)
}

// SetPrototype sets the prototype of v to proto (like Object.setPrototypeOf(v,
// proto)). Pass nil or a null *Value to set a null prototype.
func (v *Value) SetPrototype(proto *Value) error {
	if err := v.check(); err != nil {
		return err
	}

	var protoArg any

	if proto != nil {
		if err := proto.check(); err != nil {
			return err
		}

		protoArg = proto
	}

	objCtor, err := v.rt.Get("Object")
	if err != nil {
		return err
	}
	defer objCtor.Free()

	res, err := objCtor.Invoke(context.Background(), "setPrototypeOf", v, protoArg)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

// ForOf iterates over a JavaScript iterable (such as an Array, Set, Map,
// String, Generator, or custom [Symbol.iterator] object), calling fn with each
// yielded element. Each item is valid only during fn (Clone it to retain it
// after fn returns). Returning a non-nil error stops iteration immediately and
// returns that error.
func (v *Value) ForOf(ctx context.Context, fn func(item *Value) error) error {
	if err := v.check(); err != nil {
		return err
	}

	if fn == nil {
		return errors.New("callback is nil")
	}

	var stopErr error

	cb := v.rt.NewFunction(func(call *FunctionCall) (*Value, error) {
		if err := fn(call.Arg(0)); err != nil {
			stopErr = err

			return call.Runtime().NewBool(false), nil //nolint:nilerr // return false to stop JS loop cleanly
		}

		return call.Runtime().NewBool(true), nil
	})
	defer cb.Free()

	runner, err := v.rt.evalInternal("<qngg:forof>", `(iter, cb) => {
		for (const item of iter) {
			if (!cb(item)) break;
		}
	}`)
	if err != nil {
		return err
	}
	defer runner.Free()

	res, err := runner.Call(ctx, nil, v, cb)
	if err != nil {
		return err
	}

	res.Free()

	return stopErr
}
