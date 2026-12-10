package profile

import (
	"fmt"
	"io"
	"text/tabwriter"
)

// WriteText writes the category breakdown, the top functions by self samples
// and the top compiled JavaScript functions of rep to w as text tables.
func (rep *Report) WriteText(w io.Writer, top int) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	pct := func(n int) string {
		if rep.Samples == 0 {
			return "-"
		}

		return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(rep.Samples))
	}

	fmt.Fprintf(tw, "samples: %d (empty: %d)\n\n", rep.Samples, rep.Empty)
	fmt.Fprintln(tw, "self\tself%\ttotal%\tcategory\t")

	for _, c := range rep.Categories {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t\n", c.Self, pct(c.Self), pct(c.Total), c.Category)
	}

	fmt.Fprintln(tw, "\nself\tself%\ttotal%\tfunction\tmodule\tcategory\t")

	for i, f := range rep.Funcs {
		if i == top {
			break
		}

		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t\n", f.Self, pct(f.Self), pct(f.Total), f.Name, f.Module, f.Category)
	}

	fmt.Fprintln(tw, "\nincl\tincl%\t\tJS function (innermost AOT frame + helpers)\tmodule\t\t")

	for i, f := range rep.JSFuncs {
		if i == top {
			break
		}

		fmt.Fprintf(tw, "%d\t%s\t\t%s\t%s\t\t\n", f.Self, pct(f.Self), f.Name, f.Module)
	}

	if err := tw.Flush(); err != nil {
		return fmt.Errorf("profile: write report: %w", err)
	}

	return nil
}

// WriteText writes what the native samples were spent on to w as text
// tables: the busy samples of threads without wasm on the stack, then the
// samples with wasm on the stack (see Report.WriteText).
func (nr *NativeReport) WriteText(w io.Writer, top int) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)

	fmt.Fprintf(tw, "native samples: %d; idle: %d; with wasm on the stack: %d\n\n", nr.Total, nr.Idle, nr.Samples)
	fmt.Fprintln(tw, "samples\tbackground activity (threads without wasm)\t")

	for _, c := range nr.Background {
		fmt.Fprintf(tw, "%d\t%s\t\n", c.Self, c.Category)
	}

	fmt.Fprintln(tw, "\nsamples\tbackground function\tactivity\t")

	for i, f := range nr.BackgroundFuncs {
		if i == top {
			break
		}

		fmt.Fprintf(tw, "%d\t%s\t%s\t\n", f.Self, f.Name, f.Category)
	}

	fmt.Fprintln(tw)

	if err := tw.Flush(); err != nil {
		return fmt.Errorf("profile: write report: %w", err)
	}

	return nr.Report.WriteText(w, top)
}
