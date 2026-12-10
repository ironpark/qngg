package benchmarks

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/aot"
	"github.com/ironpark/qngg/typescript"
	v8 "github.com/tommie/v8go"
)

// Third-party libraries the scenarios run, unmodified from their npm
// packages (see the LICENSE file next to each).
var (
	//go:embed scenarios/marked/marked.umd.js
	markedJS string
	//go:embed scenarios/handlebars/handlebars.js
	handlebarsJS string
)

// Embedding scenarios: what Go programs embed a JavaScript engine for, each
// measured in a runtime that already loaded the code and was warmed up, as
// in a long-running server. Every scenario computes the result on QuickJS
// first and requires every other engine to return exactly the same.

// jsonRoundTripJS defines run, which parses a customer export, aggregates
// it and serializes a report.
const jsonRoundTripJS = `
function round2(x) { return Math.round(x * 100) / 100; }

function run(text) {
	const doc = JSON.parse(text);
	const byCity = {};
	let revenue = 0, orders = 0;
	const active = doc.users.filter(u => u.active && u.age >= 18);
	for (const u of active) {
		const c = byCity[u.address.city] || (byCity[u.address.city] = { users: 0, orders: 0, revenue: 0, tags: {} });
		c.users++;
		for (const o of u.orders) {
			if (o.status === "cancelled" || o.status === "refunded") continue;
			const total = o.items.reduce((s, it) => s + it.qty * it.price, 0);
			c.orders++; c.revenue += total; revenue += total; orders++;
		}
		for (const t of u.tags) c.tags[t] = (c.tags[t] || 0) + 1;
	}
	const users = active.map(u => ({
		id: u.id,
		name: u.name.toUpperCase(),
		email: u.email.toLowerCase(),
		score: round2(u.score),
		bio: u.bio.length > 40 ? u.bio.slice(0, 40) + "…" : u.bio,
		location: u.address.city + " " + u.address.zip,
		orders: u.orders.length,
		lastOrder: u.orders.length ? u.orders[u.orders.length - 1].createdAt : null,
	})).sort((a, b) => b.score - a.score || a.id - b.id);
	return JSON.stringify({
		meta: doc.meta,
		summary: { users: users.length, orders, revenue: round2(revenue) },
		cities: Object.keys(byCity).sort().map(k => Object.assign({ city: k }, byCity[k], { revenue: round2(byCity[k].revenue) })),
		users,
	});
}`

const (
	templatePage = `<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>{{title}}</title></head>
<body>
<header>
  <nav><ul>{{#each nav}}<li{{#if active}} class="active"{{/if}}><a href="{{href}}">{{title}}</a></li>{{/each}}</ul></nav>
  {{#with user}}<div class="user">Hi, {{name}}{{#if admin}} <a href="/admin">admin</a>{{/if}} ({{cartItems}} items)</div>{{/with}}
</header>
<p class="notice">{{notice}}</p>
<main>
  <h1>{{title}}</h1>
  <ol class="products">
  {{#each products}}
    {{> product currency=../currency}}
  {{else}}
    <li>No products.</li>
  {{/each}}
  </ol>
</main>
<footer>&copy; {{year}} - {{products.length}} products</footer>
</body></html>
`
	templateProduct = `<li id="p-{{id}}" class="product{{#unless inStock}} sold-out{{/unless}}" data-index="{{@index}}">
  <h2><a href="{{url}}">{{name}}</a></h2>
  {{#if saleCents}}<p class="price sale"><del>{{money priceCents currency}}</del> {{money saleCents currency}}</p>{{else}}<p class="price">{{money priceCents currency}}</p>{{/if}}
  <p>{{description}}</p>
  <p class="hl">{{{highlightHtml}}}</p>
  {{#if inStock}}<span class="stock">{{stock}} left</span>{{else}}<span class="stock">Out of stock</span>{{/if}}
  {{#if tags}}<ul class="tags">{{#each tags}}<li>{{this}}</li>{{/each}}</ul>{{/if}}
  {{#each reviews}}<blockquote data-n="{{@index}}"><b>{{author}}</b> {{rating stars}}<br>{{text}}</blockquote>{{/each}}
</li>`
)

// templateJS defines render, which renders a product listing page with a
// template Handlebars compiled once when the script was loaded.
var templateJS = handlebarsJS + `
Handlebars.registerHelper("money", function (cents, currency) { return (cents / 100).toFixed(2) + " " + currency; });
Handlebars.registerHelper("rating", function (n) { return "*".repeat(n) + "-".repeat(5 - n); });
Handlebars.registerPartial("product", ` + jsString(templateProduct) + `);
var page = Handlebars.compile(` + jsString(templatePage) + `);
function render(data) { return page(data); }
`

// markdownJS defines render, which renders Markdown to HTML with marked.
var markdownJS = markedJS + `
function render(md) { return marked.parse(md); }
`

// jsString returns s as a JavaScript string literal.
func jsString(s string) string {
	out, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}

	return string(out)
}

// scenarioWarmup runs fn until the engine has warmed up (JIT, AOT tier-up
// and inline caches) before the benchmark starts timing.
func scenarioWarmup(fn func()) {
	start := time.Now()
	for i := 0; i < 5 || (i < 2000 && time.Since(start) < 300*time.Millisecond); i++ {
		fn()
	}
}

// qnggScenarioModes are the ways a QNGG user can run the scenario code:
// interpreted, compiled ahead of time with aot.EvalBaseline, or interpreted
// with automatic tier-up of hot functions (aot.WithAOT).
var qnggScenarioModes = []string{"qngg", "qngg-aot", "qngg-aot-tierup"}

// qnggScenario creates a runtime in mode, calls setup on it, evaluates src
// as a classic (non-strict) script, as browsers, goja and v8go do, and
// returns the global function fnName.
func qnggScenario(b *testing.B, mode string, setup func(*qngg.Runtime) error, src, fnName string) *qngg.Value {
	b.Helper()

	ctx := context.Background()

	var opts []qngg.Option
	if mode == "qngg-aot-tierup" {
		opts = append(opts, aot.WithAOT())
	}

	rt, err := qngg.New(opts...)
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { rt.Close() })

	if setup != nil {
		if err := setup(rt); err != nil {
			b.Fatal(err)
		}
	}

	var v *qngg.Value

	switch mode {
	case "qngg-aot":
		var binding *aot.BaselineBinding

		v, binding, err = aot.EvalBaseline(ctx, rt, src, aot.BaselineConfig{Filename: "scenario.js", NonStrict: true})
		if err == nil {
			b.Cleanup(func() { _ = binding.Close() })
		}
	default:
		v, err = rt.Eval(ctx, src, qngg.WithFilename("scenario.js"), qngg.WithNonStrict())
	}

	if err != nil {
		b.Fatal(err)
	}

	v.Free()

	fn, err := rt.Get(fnName)
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(fn.Free)

	return fn
}

// checkString fails b if got differs from want, reporting where.
func checkString(b *testing.B, got, want string) {
	b.Helper()

	if got == want {
		return
	}

	i := 0
	for i < len(got) && i < len(want) && got[i] == want[i] {
		i++
	}

	b.Fatalf("output differs from QuickJS's at byte %d (len %d, want %d):\n got: %q\nwant: %q",
		i, len(got), len(want), excerpt(got, i), excerpt(want, i))
}

func excerpt(s string, i int) string {
	lo, hi := max(i-60, 0), min(i+60, len(s))

	return s[lo:hi]
}

// benchStringScenario benchmarks fnName(arg), which src defines and which
// returns a string, on every engine. arg is converted to JavaScript the
// idiomatic way of each engine: by QNGG and goja directly and through JSON
// for v8go, unless it is a string.
func benchStringScenario(b *testing.B, src, fnName string, arg any) {
	ctx := context.Background()

	// The QuickJS interpreter's result is the reference.
	ref := qnggScenario(b, "qngg", nil, src, fnName)

	want, err := ref.CallAs[string](ctx, nil, arg)
	if err != nil {
		b.Fatal(err)
	}

	for _, mode := range qnggScenarioModes {
		b.Run(mode, func(b *testing.B) {
			fn := qnggScenario(b, mode, nil, src, fnName)
			call := func() string {
				s, err := fn.CallAs[string](ctx, nil, arg)
				if err != nil {
					b.Fatal(err)
				}

				return s
			}

			scenarioWarmup(func() { checkString(b, call(), want) })

			for b.Loop() {
				if s := call(); len(s) != len(want) {
					checkString(b, s, want)
				}
			}
		})
	}

	b.Run("goja", func(b *testing.B) {
		vm := goja.New()
		fn := gojaFuncNamed(b, vm, src, fnName)
		call := func() string {
			v, err := fn(goja.Undefined(), vm.ToValue(arg))
			if err != nil {
				b.Fatal(err)
			}

			return v.String()
		}

		scenarioWarmup(func() { checkString(b, call(), want) })

		for b.Loop() {
			if s := call(); len(s) != len(want) {
				checkString(b, s, want)
			}
		}
	})

	b.Run("v8go", func(b *testing.B) {
		v8ctx, fn := v8FuncNamed(b, nil, src, fnName)
		iso := v8ctx.Isolate()
		call := func() string {
			var (
				in  *v8.Value
				err error
			)

			if s, ok := arg.(string); ok {
				in, err = v8.NewValue(iso, s)
			} else {
				var raw []byte
				if raw, err = json.Marshal(arg); err == nil {
					in, err = v8.JSONParse(v8ctx, string(raw))
				}
			}

			if err != nil {
				b.Fatal(err)
			}

			v, err := fn.Call(v8ctx.Global(), in)
			if err != nil {
				b.Fatal(err)
			}

			s := v.String()
			v.Release()
			in.Release()

			return s
		}

		scenarioWarmup(func() { checkString(b, call(), want) })

		for b.Loop() {
			if s := call(); len(s) != len(want) {
				checkString(b, s, want)
			}
		}
	})
}

// BenchmarkScenario measures the steady-state throughput of typical
// embedding workloads, each op one call from Go into a warmed-up runtime.
func BenchmarkScenario(b *testing.B) {
	// JSONRoundTrip: a ~535 KB JSON document from Go is parsed, filtered and
	// aggregated, and a ~95 KB report is serialized back to Go.
	b.Run("JSONRoundTrip", func(b *testing.B) {
		benchStringScenario(b, jsonRoundTripJS, "run", genJSONDoc(600))
	})

	// Template: Handlebars renders a ~50 KB product listing page (layout,
	// partial, helpers, loops, conditionals, HTML escaping) from Go data.
	b.Run("Template", func(b *testing.B) {
		benchStringScenario(b, templateJS, "render", genTemplateData(60))
	})

	// Markdown: marked renders a ~39 KB Markdown document to ~52 KB of HTML.
	b.Run("Markdown", func(b *testing.B) {
		benchStringScenario(b, markdownJS, "render", genMarkdown(30))
	})

	b.Run("RequestHandler", benchRequestHandler)

	b.Run("TypeScript", benchTypeScript)
}

// TypeScript: qngg/typescript compiles TypeScript with the Go port of the
// TypeScript 7 compiler, outside of any JavaScript engine. Its cost is the
// same whichever engine then runs the output, and goja and v8go have no
// TypeScript support of their own, so only the transpiler is measured.
func benchTypeScript(b *testing.B) {
	src := genTypeScript(14)

	js, err := typescript.Transpile("app.ts", src)
	if err != nil {
		b.Fatal(err)
	}

	// The output must run, with the same result on QuickJS and V8.
	rt, err := qngg.New()
	if err != nil {
		b.Fatal(err)
	}
	defer rt.Close()

	got, err := rt.EvalAs[int](context.Background(), js+"\nrunAll()", qngg.WithNonStrict())
	if err != nil {
		b.Fatal(err)
	}

	v8ctx, runAll := v8FuncNamed(b, nil, js, "runAll")

	v, err := runAll.Call(v8ctx.Global())
	if err != nil {
		b.Fatal(err)
	}

	if want := int(v.Integer()); got != want || got <= 0 {
		b.Fatalf("runAll() = %d on QuickJS, %d on V8", got, want)
	}

	v.Release()

	b.Run("transpile", func(b *testing.B) {
		b.SetBytes(int64(len(src)))

		for b.Loop() {
			out, err := typescript.Transpile("app.ts", src)
			if err != nil {
				b.Fatal(err)
			}

			if len(out) != len(js) {
				b.Fatalf("got %d bytes of JavaScript, want %d", len(out), len(js))
			}
		}
	})
}

// Request handler: Go calls a JavaScript handler per HTTP-like request. The
// handler routes the request with regular expressions, validates its JSON
// body, calls back into Go (lookupUser, log, checkRate) and returns a
// response that is converted back to a Go struct.

type httpRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   map[string]string `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type httpResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type apiUser struct {
	ID      int      `json:"id"`
	Name    string   `json:"name"`
	Email   string   `json:"email"`
	Roles   []string `json:"roles"`
	Plan    string   `json:"plan"`
	Credits float64  `json:"credits"`
}

const requestHandlerJS = `
const EMAIL = /^[^\s@]+@[^\s@]+\.[a-z]{2,}$/i;
const SKU = /^[A-Z]{3}-\d{4}$/;
const CATALOG = [];
for (let i = 0; i < 200; i++) {
	const words = ["pro", "lite", "max", "mini", "ultra", "lorem", "ipsum", "dolor"];
	CATALOG.push({ id: i, title: words[i % 8] + " " + words[(i * 7 + 3) % 8] + " " + (1000 + i), price: (i * 37) % 500 + 0.99 });
}

function reply(status, obj) {
	return { status, headers: { "content-type": "application/json", "x-request-status": String(status) }, body: JSON.stringify(obj) };
}

function getUser(req, m) {
	const u = lookupUser(Number(m[1]));
	if (!u) return reply(404, { error: "user " + m[1] + " not found" });
	return reply(200, { id: u.id, name: u.name, email: u.email.toLowerCase(), admin: u.roles.includes("admin"), plan: u.plan });
}

function createOrder(req, m) {
	const auth = req.headers["authorization"] || "";
	if (!auth.startsWith("Bearer ") || auth.length < 20) return reply(401, { error: "missing or invalid token" });
	const u = lookupUser(Number(m[1]));
	if (!u) return reply(404, { error: "user " + m[1] + " not found" });
	let body;
	try { body = JSON.parse(req.body); } catch (e) { return reply(400, { error: "invalid JSON body" }); }
	const errors = [];
	if (!Array.isArray(body.items) || body.items.length === 0) {
		errors.push("items: required");
	} else {
		body.items.forEach((it, i) => {
			if (typeof it.sku !== "string" || !SKU.test(it.sku)) errors.push("items[" + i + "].sku: invalid " + JSON.stringify(it.sku));
			if (!Number.isInteger(it.qty) || it.qty < 1 || it.qty > 100) errors.push("items[" + i + "].qty: out of range");
			if (typeof it.price !== "number" || !(it.price > 0)) errors.push("items[" + i + "].price: must be positive");
		});
	}
	if (body.email !== undefined && !EMAIL.test(body.email)) errors.push("email: invalid");
	if (errors.length) {
		log("warn", "order rejected for user " + u.id + ": " + errors.join("; "));
		return reply(422, { errors });
	}
	const total = body.items.reduce((s, it) => s + it.qty * it.price, 0);
	if (total > u.credits) return reply(402, { error: "insufficient credits", need: total, have: u.credits });
	log("info", "order created for " + u.name + " total=" + total.toFixed(2));
	return reply(201, {
		user: u.id,
		items: body.items.map(it => it.sku.toLowerCase() + "x" + it.qty),
		total: Math.round(total * 100) / 100,
		note: (body.note || "").trim().replace(/\s+/g, " ").slice(0, 80),
	});
}

function search(req) {
	const q = (req.query["q"] || "").trim().toLowerCase();
	if (q.length < 2) return reply(400, { error: "query too short" });
	const limit = Math.min(parseInt(req.query["limit"] || "10", 10) || 10, 50);
	const terms = q.split(/\s+/);
	const hits = CATALOG.filter(p => terms.every(t => p.title.includes(t)));
	log("debug", "search " + JSON.stringify(q) + " matched " + hits.length);
	return reply(200, { q, total: hits.length, results: hits.slice(0, limit).map(p => ({ id: p.id, title: p.title, price: p.price })) });
}

const ROUTES = [
	{ method: "GET", re: /^\/api\/users\/(\d+)$/, handler: getUser },
	{ method: "POST", re: /^\/api\/users\/(\d+)\/orders$/, handler: createOrder },
	{ method: "GET", re: /^\/api\/search$/, handler: search },
];

function handle(req) {
	if (!checkRate(req.headers["x-client-id"] || req.method + " anon")) return reply(429, { error: "slow down" });
	for (const r of ROUTES) {
		if (r.method !== req.method) continue;
		const m = r.re.exec(req.path);
		if (m) return r.handler(req, m);
	}
	return reply(404, { error: "no route for " + req.method + " " + req.path });
}`

// handlerRequests are the requests the handler benchmark cycles through,
// one per op, and the status each must get.
var handlerRequests = []struct {
	req    httpRequest
	status int
}{
	{httpRequest{Method: "GET", Path: "/api/users/7", Headers: map[string]string{"x-client-id": "c1"}}, 200},
	{httpRequest{Method: "GET", Path: "/api/users/9999", Headers: map[string]string{}}, 404},
	{httpRequest{
		Method: "POST", Path: "/api/users/3/orders",
		Headers: map[string]string{"authorization": "Bearer abcdefghijklmnopqrstuvwxyz", "content-type": "application/json", "x-client-id": "c2"},
		Body:    `{"items":[{"sku":"ABC-1234","qty":2,"price":19.99},{"sku":"XYZ-0001","qty":1,"price":5.5},{"sku":"QQQ-9876","qty":3,"price":0.75}],"email":"ada@example.org","note":"  leave   at the\n door,  please  "}`,
	}, 201},
	{httpRequest{
		Method: "POST", Path: "/api/users/3/orders",
		Headers: map[string]string{"authorization": "Bearer abcdefghijklmnopqrstuvwxyz"},
		Body:    `{"items":[{"sku":"abc-1234","qty":0,"price":19.99},{"sku":"XYZ-0001","qty":1,"price":-1}],"email":"not-an-email"}`,
	}, 422},
	{httpRequest{Method: "POST", Path: "/api/users/5/orders", Headers: map[string]string{}, Body: `{}`}, 401},
	{httpRequest{Method: "GET", Path: "/api/search", Query: map[string]string{"q": "  Lorem PRO ", "limit": "5"}, Headers: map[string]string{"x-client-id": "c3"}}, 200},
	{httpRequest{Method: "GET", Path: "/api/search", Query: map[string]string{"q": "a"}, Headers: map[string]string{}}, 400},
	{httpRequest{Method: "DELETE", Path: "/api/users/1", Headers: map[string]string{}}, 404},
}

// apiBackend is the Go side the handler calls into.
type apiBackend struct {
	users map[int]*apiUser
	rate  map[string]int
	logs  int
}

func newAPIBackend() *apiBackend {
	be := &apiBackend{users: map[int]*apiUser{}, rate: map[string]int{}}
	plans := []string{"free", "team", "enterprise"}

	for id := 1; id <= 20; id++ {
		u := &apiUser{ID: id, Name: fmt.Sprintf("%s %s", firstNames[id%len(firstNames)], lastNames[id%len(lastNames)]),
			Roles: []string{"user"}, Plan: plans[id%3], Credits: float64(id * 25)}
		u.Email = fmt.Sprintf("User%d@Example.COM", id)

		if id%4 == 3 {
			u.Roles = append(u.Roles, "admin")
		}

		be.users[id] = u
	}

	return be
}

func (be *apiBackend) lookupUser(id int) *apiUser { return be.users[id] }

func (be *apiBackend) log(level, msg string) { be.logs += len(level) + len(msg) }

func (be *apiBackend) checkRate(key string) bool {
	be.rate[key]++

	return true
}

func benchRequestHandler(b *testing.B) {
	ctx := context.Background()

	qnggSetup := func(be *apiBackend) func(*qngg.Runtime) error {
		return func(rt *qngg.Runtime) error {
			if err := rt.Set("lookupUser", be.lookupUser); err != nil {
				return err
			}

			if err := rt.Set("log", be.log); err != nil {
				return err
			}

			return rt.Set("checkRate", be.checkRate)
		}
	}

	// The QuickJS interpreter's responses are the reference.
	ref := qnggScenario(b, "qngg", qnggSetup(newAPIBackend()), requestHandlerJS, "handle")
	want := make([]httpResponse, len(handlerRequests))

	for i, hr := range handlerRequests {
		resp, err := ref.CallAs[httpResponse](ctx, nil, hr.req)
		if err != nil {
			b.Fatal(err)
		}

		if resp.Status != hr.status {
			b.Fatalf("%s %s: got status %d, want %d: %s", hr.req.Method, hr.req.Path, resp.Status, hr.status, resp.Body)
		}

		want[i] = resp
	}

	// run benchmarks handle, one request per op. It checks every response
	// during warmup and the status of every response afterwards.
	run := func(b *testing.B, handle func(req *httpRequest) httpResponse) {
		b.Helper()

		scenarioWarmup(func() {
			for i := range handlerRequests {
				if got := handle(&handlerRequests[i].req); !reflect.DeepEqual(got, want[i]) {
					b.Fatalf("request %d: got %+v, want %+v", i, got, want[i])
				}
			}
		})

		i := 0
		for b.Loop() {
			hr := &handlerRequests[i%len(handlerRequests)]
			if got := handle(&hr.req); got.Status != hr.status {
				b.Fatalf("request %d: got status %d, want %d", i, got.Status, hr.status)
			}

			i++
		}
	}

	for _, mode := range qnggScenarioModes {
		b.Run(mode, func(b *testing.B) {
			fn := qnggScenario(b, mode, qnggSetup(newAPIBackend()), requestHandlerJS, "handle")

			run(b, func(req *httpRequest) httpResponse {
				resp, err := fn.CallAs[httpResponse](ctx, nil, req)
				if err != nil {
					b.Fatal(err)
				}

				return resp
			})
		})
	}

	b.Run("goja", func(b *testing.B) {
		be := newAPIBackend()
		vm := goja.New()
		vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))

		for name, fn := range map[string]any{"lookupUser": be.lookupUser, "log": be.log, "checkRate": be.checkRate} {
			if err := vm.Set(name, fn); err != nil {
				b.Fatal(err)
			}
		}

		handle := gojaFuncNamed(b, vm, requestHandlerJS, "handle")

		run(b, func(req *httpRequest) httpResponse {
			v, err := handle(goja.Undefined(), vm.ToValue(req))
			if err != nil {
				b.Fatal(err)
			}

			var resp httpResponse
			if err := vm.ExportTo(v, &resp); err != nil {
				b.Fatal(err)
			}

			return resp
		})
	})

	// v8go has no conversion of Go values: requests, users and responses go
	// through JSON, and the callbacks read their arguments directly.
	b.Run("v8go", func(b *testing.B) {
		be := newAPIBackend()
		v8ctx, handle := v8FuncNamed(b, func(iso *v8.Isolate, global *v8.ObjectTemplate) error {
			lookup := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				u := be.lookupUser(int(info.Args()[0].Int32()))
				if u == nil {
					return v8.Null(iso)
				}

				raw, _ := json.Marshal(u)
				v, _ := v8.JSONParse(info.Context(), string(raw))

				return v
			})

			logFn := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				args := info.Args()
				be.log(args[0].String(), args[1].String())

				return nil
			})

			rate := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
				v, _ := v8.NewValue(iso, be.checkRate(info.Args()[0].String()))

				return v
			})

			for name, fn := range map[string]*v8.FunctionTemplate{"lookupUser": lookup, "log": logFn, "checkRate": rate} {
				if err := global.Set(name, fn); err != nil {
					return err
				}
			}

			return nil
		}, requestHandlerJS, "handle")

		run(b, func(req *httpRequest) httpResponse {
			raw, err := json.Marshal(req)
			if err != nil {
				b.Fatal(err)
			}

			in, err := v8.JSONParse(v8ctx, string(raw))
			if err != nil {
				b.Fatal(err)
			}

			v, err := handle.Call(v8ctx.Global(), in)
			if err != nil {
				b.Fatal(err)
			}

			out, err := v8.JSONStringify(v8ctx, v)
			if err != nil {
				b.Fatal(err)
			}

			in.Release()
			v.Release()

			var resp httpResponse
			if err := json.Unmarshal([]byte(out), &resp); err != nil {
				b.Fatal(err)
			}

			return resp
		})
	})
}
