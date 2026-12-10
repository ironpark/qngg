package workload

import (
	"context"
	"fmt"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/benchmarks/octane"
)

// Octane lists the 8 Octane 2.0 core suites, evaluated under AOT
// (aot.EvalBaseline). An iteration runs every benchmark of the suite once.
func Octane() []Workload {
	suites := octane.Suites()
	out := make([]Workload, len(suites))

	for i, s := range suites {
		out[i] = Workload{
			Set:  "octane",
			Name: s.Name,
			Start: func(ctx context.Context, opts ...qngg.Option) (Session, error) {
				return startOctane(ctx, s, opts)
			},
		}
	}

	return out
}

func startOctane(ctx context.Context, s octane.Suite, opts []qngg.Option) (*scriptSession, error) {
	return startScript(ctx, s.Source, aot.BaselineConfig{Filename: s.Name + ".js", NonStrict: true}, opts)
}

// scriptSession is a script evaluated under AOT that defines the global
// functions run (one iteration) and tearDown (verification).
type scriptSession struct {
	rt       *qngg.Runtime
	binding  *aot.BaselineBinding
	run      *qngg.Value
	tearDown *qngg.Value
}

func startScript(ctx context.Context, src string, cfg aot.BaselineConfig, opts []qngg.Option) (*scriptSession, error) {
	rt, err := qngg.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("new runtime: %w", err)
	}

	sess := &scriptSession{rt: rt}

	v, binding, err := aot.EvalBaseline(ctx, rt, src, cfg)
	if err != nil {
		sess.Close()

		return nil, fmt.Errorf("eval: %w", err)
	}

	v.Free()

	sess.binding = binding

	if sess.run, err = rt.Get("run"); err != nil {
		sess.Close()

		return nil, fmt.Errorf("get run: %w", err)
	}

	if sess.tearDown, err = rt.Get("tearDown"); err != nil {
		sess.Close()

		return nil, fmt.Errorf("get tearDown: %w", err)
	}

	return sess, nil
}

func (s *scriptSession) Runtime() *qngg.Runtime { return s.rt }

func (s *scriptSession) Iterate(ctx context.Context) error {
	v, err := s.run.Call(ctx, nil)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}

	v.Free()

	return nil
}

func (s *scriptSession) Verify(ctx context.Context) error {
	v, err := s.tearDown.Call(ctx, nil)
	if err != nil {
		return fmt.Errorf("tearDown: %w", err)
	}

	v.Free()

	return nil
}

func (s *scriptSession) Stats() string {
	if s.binding == nil {
		return ""
	}

	return fmt.Sprintf("%+v", s.binding.Stats())
}

func (s *scriptSession) Close() {
	for _, v := range []*qngg.Value{s.run, s.tearDown} {
		if v != nil {
			v.Free()
		}
	}

	if s.binding != nil {
		_ = s.binding.Close()
	}

	_ = s.rt.Close()
}
