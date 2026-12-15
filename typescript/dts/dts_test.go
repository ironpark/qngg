package dts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ironpark/exits"
	"github.com/ironpark/exits/ts/core"
	"github.com/stretchr/testify/require"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/typescript/dts"
)

func ExampleBuilder() {
	var b dts.Builder
	b.Global("greet", func(name string) string { return "Hello " + name })
	b.Module("env", map[string]any{"version": "1.0"})
	src, err := b.Render()
	if err != nil {
		panic(err)
	}
	fmt.Print(src)
	// Output:
	// declare const greet: (arg0: string) => string;
	// declare module "env" {
	//   export const version: string;
	//   const __exports: {
	//     version: typeof version;
	//   };
	//   export default __exports;
	// }
}

type Meta struct {
	ID int64 `json:"id,string"`
}
type user struct {
	*Meta  `json:"ignored"`
	Name   string `json:"display-name,omitempty"`
	Secret string `json:"-"`
	hidden int
	Next   *user
}

func (*user) Hello(context.Context, string) (string, error) { return "", nil }

type page[T any] struct {
	Items []T
	Index map[int]T
}

func declarations(t *testing.T) string {
	t.Helper()
	var b dts.Builder
	b.Global("findUser", func(context.Context, user, ...int64) (*user, bool, error) { return nil, false, nil })
	b.Global("saveUser", qngg.Async(func(context.Context, *user) error { return nil }))
	b.Global("report", func(string) error { return nil })
	b.Global("noop", func() {})
	b.Global("decode", func([]byte, int64, *big.Int) ([]byte, int64, big.Int, time.Time, error) { panic("unused") })
	b.Global("rawData", json.RawMessage{})
	b.Module("host:users", map[string]any{"list": qngg.Async(func(string) (page[*user], error) { panic("unused") }), "version": "1"})
	src, err := b.Render()
	require.NoError(t, err)
	again, err := b.Render()
	require.NoError(t, err)
	require.Equal(t, src, again)
	return src
}

func TestGolden(t *testing.T) {
	src := declarations(t)
	want, err := os.ReadFile("testdata/host.d.ts")
	require.NoError(t, err)
	require.Equal(t, string(want), src)
}

func TestCheck(t *testing.T) {
	src := declarations(t)
	const good = `import users, { list } from "host:users";
async function check(data: ArrayBuffer, id: bigint) {
 const [buf, count, n, stamp] = decode(data, id, id);
 buf?.slice(0); count.toFixed(); n.toString(); stamp.getTime();
 const [u, ok] = findUser({"display-name":"Ada"}, 1, 2);
 if (ok && u) report(u.Hello(u["display-name"]));
 const saved: Promise<void> = saveUser(u);
 await saved;
 const page = await list(users.version);
 page.Items?.[0]?.Next?.Hello("x");
 page.Index?.["1"]?.id?.toFixed();
}`
	for _, tc := range []struct {
		bad  string
		code int
	}{
		{"", 0},
		{`report(42)`, 2345},
		{`list(1)`, 2345},
		{`findUser({Secret:"x"})`, 2353},
		{`saveUser(null).toFixed()`, 2339},
		{`users.missing()`, 2339},
	} {
		opts := exits.DefaultVirtualCompilerOptions()
		if tc.code == 0 {
			opts.SkipLibCheck = core.TSFalse
		}
		p, err := exits.NewVirtual(t.Context(), map[string]string{
			"host.d.ts": src,
			"usage.ts":  good + "\n" + tc.bad,
		}, exits.WithCompilerOptions(opts))
		require.NoError(t, err)
		ds := p.Diagnostics(t.Context())
		if tc.code == 0 {
			require.Empty(t, ds)
		} else {
			require.Len(t, ds, 1, tc.bad)
			require.EqualValues(t, tc.code, ds[0].Code, ds)
		}
	}
}

func TestMapper(t *testing.T) {
	mapper := qngg.TagFieldNameMapper("json", true)
	b := dts.Builder{FieldNameMapper: mapper}
	value := &user{Meta: &Meta{ID: 42}}
	b.Global("account", value)
	src, err := b.Render()
	require.NoError(t, err)
	require.Contains(t, src, "hello: (arg0: string) => string;")
	require.Contains(t, src, "id?: number;")
	require.Contains(t, src, `"display-name": string;`)
	rt, err := qngg.New(qngg.WithFieldNameMapper(mapper))
	require.NoError(t, err)
	defer rt.Close()
	require.NoError(t, rt.Set("account", value))
	ok, err := rt.EvalAs[bool](t.Context(), `account.id === 42 && account["display-name"] === "" &&
 typeof account.hello === "function" && !("Secret" in account)`)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestInvalid(t *testing.T) {
	for _, setup := range []func(*dts.Builder){
		func(b *dts.Builder) { b.Global("not valid", 1) },
		func(b *dts.Builder) { b.Global("class", 1) },
		func(b *dts.Builder) { b.Module("./local", nil) },
		func(b *dts.Builder) { b.Module("env", map[string]any{"bad-name": 1}) },
		func(b *dts.Builder) { b.Global("bad", qngg.Async(1)) },
		func(b *dts.Builder) { b.Global("bad", qngg.Async(func(*qngg.Value) {})) },
	} {
		var b dts.Builder
		setup(&b)
		src, err := b.Render()
		require.Error(t, err)
		require.Empty(t, src)
	}
}
