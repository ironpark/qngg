package qngg

import (
	"context"
	"fmt"
	"strings"
)

// ConsoleLevel identifies the console method invoked by JavaScript.
type ConsoleLevel string

const (
	ConsoleLog   ConsoleLevel = "log"
	ConsoleInfo  ConsoleLevel = "info"
	ConsoleWarn  ConsoleLevel = "warn"
	ConsoleError ConsoleLevel = "error"
	ConsoleDebug ConsoleLevel = "debug"
)

// ConsoleMessage is passed to a ConsoleHandler configured with
// WithConsoleHandler. Args are borrowed JavaScript values valid only during the
// handler call; Clone them or convert them with As/String inside the handler.
type ConsoleMessage struct {
	Level ConsoleLevel
	Args  []*Value
}

// Text formats Args separated by single spaces using JavaScript String()
// semantics, matching console.log output.
func (m ConsoleMessage) Text() string {
	if len(m.Args) == 0 {
		return ""
	}

	parts := make([]string, len(m.Args))
	for i, arg := range m.Args {
		parts[i] = arg.String()
	}

	return strings.Join(parts, " ")
}

// ConsoleHandler handles structured console output from JavaScript.
type ConsoleHandler func(msg ConsoleMessage)

func (r *Runtime) installHooks() error {
	if r.config.consoleHandler != nil {
		if err := r.installConsoleHook(); err != nil {
			return fmt.Errorf("failed to install console handler: %w", err)
		}
	}

	if r.config.timeSource != nil {
		if err := r.installTimeHook(); err != nil {
			return fmt.Errorf("failed to install time source: %w", err)
		}
	}

	if r.config.randSource != nil {
		if err := r.installRandHook(); err != nil {
			return fmt.Errorf("failed to install rand source: %w", err)
		}
	}

	return nil
}

func (r *Runtime) evalInternal(name, src string) (*Value, error) {
	prev := r.internalEval

	r.internalEval = true
	defer func() { r.internalEval = prev }()

	return r.Eval(context.Background(), src, WithFilename(name))
}

func (r *Runtime) installConsoleHook() error {
	handler := r.config.consoleHandler

	dispatch := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		args := call.Args()
		if len(args) == 0 {
			return nil, nil
		}

		handler(ConsoleMessage{
			Level: ConsoleLevel(args[0].String()),
			Args:  args[1:],
		})

		return nil, nil
	})
	defer dispatch.Free()

	installer, err := r.evalInternal("<qngg:console>", `(dispatch) => {
		const c = globalThis.console || (globalThis.console = {});
		for (const level of ["log", "info", "warn", "error", "debug"]) {
			c[level] = (...args) => dispatch(level, ...args);
		}
	}`)
	if err != nil {
		return err
	}
	defer installer.Free()

	res, err := installer.Call(context.Background(), nil, dispatch)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

func (r *Runtime) installTimeHook() error {
	source := r.config.timeSource

	nowFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		t := source()
		ms := float64(t.UnixNano()) / nanosToMillis

		return call.Runtime().NewFloat64(ms), nil
	})
	defer nowFn.Free()

	installer, err := r.evalInternal("<qngg:time>", `(nowMs) => {
		const OrigDate = globalThis.Date;
		function MockDate(...args) {
			if (!new.target) {
				return new OrigDate(nowMs()).toString();
			}
			if (args.length === 0) {
				return Reflect.construct(OrigDate, [nowMs()], new.target);
			}
			return Reflect.construct(OrigDate, args, new.target);
		}
		MockDate.prototype = OrigDate.prototype;
		Object.setPrototypeOf(MockDate, OrigDate);
		MockDate.now = () => Math.trunc(nowMs());
		MockDate.parse = OrigDate.parse.bind(OrigDate);
		MockDate.UTC = OrigDate.UTC.bind(OrigDate);
		globalThis.Date = MockDate;
	}`)
	if err != nil {
		return err
	}
	defer installer.Free()

	res, err := installer.Call(context.Background(), nil, nowFn)
	if err != nil {
		return err
	}

	res.Free()

	return nil
}

func (r *Runtime) installRandHook() error {
	source := r.config.randSource

	randFn := r.NewFunction(func(call *FunctionCall) (*Value, error) {
		return call.Runtime().NewFloat64(source()), nil
	})
	defer randFn.Free()

	mathObj, err := r.Get("Math")
	if err != nil {
		return err
	}
	defer mathObj.Free()

	return mathObj.Set("random", randFn)
}
