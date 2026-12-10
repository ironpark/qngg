package benchmarks

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Deterministic inputs for the scenario and cold-start benchmarks. Every
// generator uses its own fixed-seed PRNG, so the inputs, and with them the
// outputs the benchmarks compare across engines, are the same in every run.

// rng is a small xorshift64* generator, so that the inputs do not depend on
// math/rand's algorithm.
type rng uint64

func (r *rng) next() uint64 {
	x := uint64(*r)
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	*r = rng(x)

	return x * 2685821657736338717
}

func (r *rng) intn(n int) int { return int(r.next() % uint64(n)) }

func (r *rng) pick(s []string) string { return s[r.intn(len(s))] }

// title upper-cases the first letter of each ASCII word of s.
func title(s string) string {
	w := strings.Fields(s)
	for i, x := range w {
		w[i] = strings.ToUpper(x[:1]) + x[1:]
	}

	return strings.Join(w, " ")
}

func (r *rng) words(n int) string {
	w := make([]string, n)
	for i := range w {
		w[i] = r.pick(loremWords)
	}

	return strings.Join(w, " ")
}

var loremWords = strings.Fields(`lorem ipsum dolor sit amet consectetur adipiscing elit sed do eiusmod
tempor incididunt ut labore et dolore magna aliqua enim ad minim veniam quis nostrud exercitation
ullamco laboris nisi aliquip ex ea commodo consequat duis aute irure in reprehenderit voluptate velit
esse cillum fugiat nulla pariatur excepteur sint occaecat cupidatat non proident sunt culpa qui
officia deserunt mollit anim id est laborum runtime engine sandbox module request handler cache`)

var (
	firstNames = []string{"Ada", "Grace", "Linus", "Ken", "Barbara", "Edsger", "Margaret", "Dennis", "Radia", "Frances", "Guido", "Yukihiro"}
	lastNames  = []string{"Lovelace", "Hopper", "Torvalds", "Thompson", "Liskov", "Dijkstra", "Hamilton", "Ritchie", "Perlman", "Allen", "van Rossum", "Matsumoto"}
	cities     = []string{"Seoul", "Berlin", "Lisbon", "Austin", "Osaka", "Toronto", "Nairobi", "Lima", "Oslo", "Hanoi"}
	tagNames   = []string{"vip", "beta", "churn-risk", "newsletter", "mobile", "enterprise", "trial", "partner"}
	statuses   = []string{"paid", "paid", "paid", "shipped", "shipped", "pending", "cancelled", "refunded"}
)

// JSON round trip: a customer export, about 535 KB for 600 users.

type jsonDocItem struct {
	SKU   string  `json:"sku"`
	Qty   int     `json:"qty"`
	Price float64 `json:"price"`
}

type jsonDocOrder struct {
	ID        int           `json:"id"`
	Status    string        `json:"status"`
	Currency  string        `json:"currency"`
	CreatedAt string        `json:"createdAt"`
	Items     []jsonDocItem `json:"items"`
}

type jsonDocUser struct {
	ID      int      `json:"id"`
	Name    string   `json:"name"`
	Email   string   `json:"email"`
	Active  bool     `json:"active"`
	Age     int      `json:"age"`
	Score   float64  `json:"score"`
	Bio     string   `json:"bio"`
	Tags    []string `json:"tags"`
	Address struct {
		Street string `json:"street"`
		City   string `json:"city"`
		Zip    string `json:"zip"`
		Geo    struct {
			Lat float64 `json:"lat"`
			Lng float64 `json:"lng"`
		} `json:"geo"`
	} `json:"address"`
	Orders []jsonDocOrder `json:"orders"`
}

func genJSONDoc(users int) string {
	r := rng(0x9e3779b97f4a7c15)

	doc := struct {
		Meta  map[string]any `json:"meta"`
		Users []jsonDocUser  `json:"users"`
	}{
		Meta: map[string]any{"version": 3, "region": "eu-west", "generatedAt": "2026-01-02T03:04:05Z", "source": "crm-export"},
	}

	orderID := 1000
	for i := range users {
		u := jsonDocUser{
			ID:     i + 1,
			Name:   r.pick(firstNames) + " " + r.pick(lastNames),
			Active: r.intn(5) != 0,
			Age:    14 + r.intn(60),
			Score:  float64(r.intn(100000)) / 997,
			Bio:    r.words(8 + r.intn(16)),
			Orders: []jsonDocOrder{},
		}
		u.Email = fmt.Sprintf("%s.%d@Example.COM", strings.ToLower(strings.ReplaceAll(u.Name, " ", ".")), u.ID)

		for range 1 + r.intn(3) {
			u.Tags = append(u.Tags, r.pick(tagNames))
		}

		u.Address.Street = fmt.Sprintf("%d %s Street", 1+r.intn(999), title(r.pick(loremWords)))
		u.Address.City = r.pick(cities)
		u.Address.Zip = fmt.Sprintf("%05d", r.intn(100000))
		u.Address.Geo.Lat = float64(r.intn(180000))/1000 - 90
		u.Address.Geo.Lng = float64(r.intn(360000))/1000 - 180

		for range r.intn(6) {
			orderID++
			o := jsonDocOrder{
				ID:        orderID,
				Status:    r.pick(statuses),
				Currency:  "EUR",
				CreatedAt: fmt.Sprintf("2025-%02d-%02dT%02d:%02d:00Z", 1+r.intn(12), 1+r.intn(28), r.intn(24), r.intn(60)),
			}

			for range 1 + r.intn(4) {
				o.Items = append(o.Items, jsonDocItem{
					SKU:   fmt.Sprintf("%c%c%c-%04d", 'A'+r.intn(26), 'A'+r.intn(26), 'A'+r.intn(26), r.intn(10000)),
					Qty:   1 + r.intn(5),
					Price: float64(99+r.intn(20000)) / 100,
				})
			}

			u.Orders = append(u.Orders, o)
		}

		doc.Users = append(doc.Users, u)
	}

	out, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}

	return string(out)
}

// Template rendering: the data of a product listing page, decoded into
// generic Go values as if from an API or database.

func genTemplateData(products int) map[string]any {
	r := rng(0x243f6a8885a308d3)

	type review struct {
		Author string `json:"author"`
		Stars  int    `json:"stars"`
		Text   string `json:"text"`
	}

	type product struct {
		ID          int      `json:"id"`
		Name        string   `json:"name"`
		URL         string   `json:"url"`
		PriceCents  int      `json:"priceCents"`
		SaleCents   int      `json:"saleCents,omitempty"`
		InStock     bool     `json:"inStock"`
		Stock       int      `json:"stock"`
		Description string   `json:"description"`
		Highlight   string   `json:"highlightHtml"`
		Tags        []string `json:"tags"`
		Reviews     []review `json:"reviews"`
	}

	type navLink struct {
		Title  string `json:"title"`
		Href   string `json:"href"`
		Active bool   `json:"active"`
	}

	page := struct {
		Title    string    `json:"title"`
		User     any       `json:"user"`
		Currency string    `json:"currency"`
		Nav      []navLink `json:"nav"`
		Products []product `json:"products"`
		Notice   string    `json:"notice"`
		Year     int       `json:"year"`
	}{
		Title:    `Tools & Gadgets <Winter "Sale">`,
		User:     map[string]any{"name": "Ada <script>alert(1)</script>", "admin": true, "cartItems": 3},
		Currency: "EUR",
		Notice:   `Free shipping on orders > €50 & returns within 30 days`,
		Year:     2026,
	}

	for i, n := range []string{"Home", "Tools", "Gadgets", "Outlet", "Help"} {
		page.Nav = append(page.Nav, navLink{Title: n, Href: "/" + strings.ToLower(n), Active: i == 1})
	}

	for i := range products {
		p := product{
			ID:          i + 1,
			Name:        fmt.Sprintf("%s %s <%d> & \"Pro\"", title(r.pick(loremWords)), title(r.pick(loremWords)), i),
			PriceCents:  500 + r.intn(50000),
			InStock:     r.intn(4) != 0,
			Description: r.words(15 + r.intn(25)),
			Highlight:   "<em>" + r.words(3) + "</em>",
		}
		p.URL = fmt.Sprintf("/p/%d?ref=list&sort=price", p.ID)

		if p.InStock {
			p.Stock = 1 + r.intn(40)
		}

		if r.intn(3) == 0 {
			p.SaleCents = p.PriceCents * 8 / 10
		}

		for range r.intn(4) {
			p.Tags = append(p.Tags, r.pick(tagNames))
		}

		for range r.intn(4) {
			p.Reviews = append(p.Reviews, review{Author: r.pick(firstNames), Stars: 1 + r.intn(5), Text: r.words(6+r.intn(12)) + " <3 & 'more'"})
		}

		page.Products = append(page.Products, p)
	}

	raw, err := json.Marshal(page)
	if err != nil {
		panic(err)
	}

	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}

	return out
}

// Markdown rendering: a technical document with headings, inline markup,
// lists, code blocks, block quotes and GFM tables.

func genMarkdown(sections int) string {
	r := rng(0x13198a2e03707344)

	var sb strings.Builder

	sb.WriteString("# Embedding JavaScript in Go\n\nThis document is *generated* for benchmarking & contains <html> characters.\n\n")

	for s := range sections {
		fmt.Fprintf(&sb, "## %d. %s %s\n\n", s+1, title(r.pick(loremWords)), r.words(3))

		for range 2 + r.intn(2) {
			fmt.Fprintf(&sb, "%s **%s** %s *%s* %s `%s()` see [%s](https://example.com/docs/%d#s%d \"%s\"). %s & %s < %s.\n\n",
				title(r.words(6)), r.words(2), r.words(5), r.words(2), r.words(4), r.pick(loremWords),
				r.words(2), s, r.intn(100), r.pick(loremWords), r.words(7), r.pick(loremWords), r.pick(loremWords))
		}

		for i := range 3 + r.intn(3) {
			fmt.Fprintf(&sb, "- %s `%s`\n", r.words(5+r.intn(5)), r.pick(loremWords))

			if i == 1 {
				fmt.Fprintf(&sb, "  - %s\n  - **%s** %s\n", r.words(4), r.pick(loremWords), r.words(3))
			}
		}

		sb.WriteString("\n")

		switch s % 3 {
		case 0:
			fmt.Fprintf(&sb, "```go\nfunc handle%d(ctx context.Context, rt *qngg.Runtime) error {\n\tv, err := rt.Eval(ctx, \"%s(%d)\")\n\tif err != nil {\n\t\treturn err\n\t}\n\tdefer v.Free()\n\treturn nil // <done> & ok\n}\n```\n\n",
				s, r.pick(loremWords), r.intn(1000))
		case 1:
			sb.WriteString("| Option | Default | Description |\n| --- | :---: | --- |\n")

			for range 3 + r.intn(3) {
				fmt.Fprintf(&sb, "| `%s` | %d | %s |\n", r.pick(loremWords), r.intn(1000), r.words(6))
			}

			sb.WriteString("\n")
		case 2:
			fmt.Fprintf(&sb, "> **Note:** %s\n> %s\n\n1. %s\n2. %s\n3. %s\n\n", r.words(10), r.words(8), r.words(5), r.words(6), r.words(4))
		}
	}

	return sb.String()
}

// TypeScript transpile: a script (no imports or exports) of typical
// application TypeScript: enums, generics, interfaces, abstract classes,
// parameter properties, private fields, type guards and optional chaining.

func genTypeScript(blocks int) string {
	var sb strings.Builder

	for i := range blocks {
		fmt.Fprintf(&sb, `
enum Status%[1]d { Active = "active", Disabled = "disabled", Pending = "pending" }

interface Entity%[1]d<T extends object = {}> {
	readonly id: number;
	status: Status%[1]d;
	meta?: Partial<T>;
	tags: ReadonlyArray<string>;
}

type Handler%[1]d<E> = (event: E, ctx: { retries: number }) => Promise<void> | void;
type Keys%[1]d = keyof Entity%[1]d;

abstract class Repository%[1]d<T extends Entity%[1]d<{ email: string }>> {
	protected readonly items = new Map<number, T>();
	#hits = 0;

	constructor(private readonly name: string, public limit: number = 100) {}

	abstract validate(item: T): item is T & { status: Status%[1]d.Active };

	add(item: T): this {
		if (this.items.size >= this.limit) throw new RangeError(`+"`${this.name} is full (${this.limit})`"+`);
		if (!this.validate(item)) return this;
		this.items.set(item.id, item);
		return this;
	}

	find(pred: (item: T) => boolean): T | undefined {
		this.#hits++;
		for (const v of this.items.values()) if (pred(v)) return v;
		return undefined;
	}

	get hits(): number { return this.#hits; }
	get size(): number { return this.items.size; }
}

class UserRepo%[1]d extends Repository%[1]d<Entity%[1]d<{ email: string }>> {
	override validate(item: Entity%[1]d<{ email: string }>): item is Entity%[1]d<{ email: string }> & { status: Status%[1]d.Active } {
		return item.status === Status%[1]d.Active && !!item.meta?.email?.includes("@");
	}
}

function summarize%[1]d<T extends Entity%[1]d>(items: readonly T[], opts: { by?: "status" | "id"; limit?: number } = {}): Record<string, number> {
	const out: Record<string, number> = {};
	for (const it of items.slice(0, opts.limit ?? items.length)) {
		const k = String(it[opts.by ?? "status"] as unknown);
		out[k] = (out[k] ?? 0) + 1;
	}
	return out;
}

const handlers%[1]d: Handler%[1]d<{ kind: "created" | "deleted"; id: number }>[] = [
	(e) => { void e.id; },
	async (e, ctx) => { if (ctx.retries > 3) throw new Error(`+"`gave up on ${e.kind}`"+`); },
];

function assertNever%[1]d(x: never): never { throw new Error("unexpected " + (x as unknown as string)); }

function run%[1]d(): number {
	const repo = new UserRepo%[1]d("users-%[1]d", 50);
	for (let i = 0; i < 20; i++) {
		repo.add({ id: i, status: i %% 3 === 0 ? Status%[1]d.Pending : Status%[1]d.Active, meta: { email: i %% 4 ? "u" + i + "@x.io" : "none" }, tags: ["t" + (i %% 5)] });
	}
	const found = repo.find((u) => u.tags[0] === "t2");
	const summary = summarize%[1]d([...Array(10).keys()].map((id) => ({ id, status: Status%[1]d.Active, tags: [] as string[] })));
	return repo.size + (found?.id ?? -1) + (summary[Status%[1]d.Active] ?? 0) + handlers%[1]d.length;
}
`, i)
	}

	sb.WriteString("\nfunction runAll(): number {\n\tlet s = 0;\n")

	for i := range blocks {
		fmt.Fprintf(&sb, "\ts += run%d();\n", i)
	}

	sb.WriteString("\treturn s;\n}\n")

	return sb.String()
}
