package scanblocks

import "testing"

func TestTableText(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"rows":            {"<fcel>a<fcel>b<nl><fcel>c<fcel>d<nl>", "a\tb\nc\td"},
		"no last row end": {"<fcel>a<nl><fcel>b", "a\nb"},
		"an empty cell":   {"<fcel>a<ecel><fcel>c<nl><ecel><fcel>b<ecel><nl>", "a\t\tc\n\tb"},
		"joined across":   {"<fcel>head<lcel><fcel>x<nl><fcel>a<fcel>b<fcel>c<nl>", "head\t\tx\na\tb\tc"},
		"joined down":     {"<fcel>two<fcel>a<nl><ucel><fcel>b<nl>", "two\ta\n\tb"},
		"joined square":   {"<fcel>s<lcel><fcel>a<nl><ucel><xcel><fcel>b<nl>", "s\t\ta\n\t\tb"},
		"tabs and ends":   {"<fcel> one\ttwo\nthree <fcel>x<nl>", "one two three\tx"},
		"an empty row":    {"<ecel><ecel><nl><fcel>a<nl>", "a"},
		"all empty":       {"<ecel><nl>", ""},
		"words around":    {"Sum<nl><fcel>a<nl>after", "Sum\na\nafter"},
		"no OTSL":         {" a | b\nc ", "a | b\nc"},
		"a row end alone": {"see <nl> here", "see <nl> here"},
	} {
		if got := tableText(c.in); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
