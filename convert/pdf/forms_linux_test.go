//go:build linux

package pdf_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"atoom.id/convert"
	"atoom.id/convert/pdf"
	"atoom.id/convert/pdf/internal/pdftest"
)

// lines is the text of an answer of one page, its lines joined with "|".
func lines(t *testing.T, d driver, data []byte) (text string, unread, cut bool) {
	t.Helper()
	res := d.answered(t, data)
	var all []string
	for _, p := range res.GetPieces() {
		all = append(all, p.GetText())
	}
	return strings.ReplaceAll(strings.Join(all, "|"), "\n", "|"), res.GetExtent().GetTextUnread(), res.GetExtent().GetTextCut()
}

// check converts a file and compares the text and the mark of what was not read.
func check(t *testing.T, d driver, data []byte, want string, unread bool) {
	t.Helper()
	got, gotUnread, cut := lines(t, d, data)
	if got != want || gotUnread != unread || cut {
		t.Errorf("text %q, unread %v, cut %v; want %q, unread %v", got, gotUnread, cut, want, unread)
	}
}

func text(name, value string, y int) pdftest.Annot {
	return pdftest.Widget(name, value, [4]int{60, y, 300, y + 12})
}

func page(annots ...pdftest.Annot) []byte {
	return pdftest.Form("", pdftest.FormPage{Annots: annots})
}

// The values of filled fields are read, with an appearance or without one, after the text of the page and from its top to its foot.
func TestFieldsOfAForm(t *testing.T) {
	d := start(t, driverBin, nil)
	drawn := text("drawn", "Drawn value", 600)
	drawn.Shows = "Drawn value"
	for name, entries := range map[string]string{"as it is": "", "appearances asked for": "/NeedAppearances true"} {
		t.Run(name, func(t *testing.T) {
			file := pdftest.Form(entries, pdftest.FormPage{
				Lines:  []pdftest.Line{{X: 20, Y: 750, Text: "Application"}},
				Annots: []pdftest.Annot{text("low", "Роттердам", 500), drawn, text("top", "first line\rsecond line", 700)},
			})
			check(t, d, file, "Application|first line|second line|Drawn value|Роттердам", false)
		})
	}
	t.Run("a page of values alone, and a second page", func(t *testing.T) {
		file := pdftest.Form("",
			pdftest.FormPage{Annots: []pdftest.Annot{text("a", "alpha", 700)}},
			pdftest.FormPage{Annots: []pdftest.Annot{text("b", "beta", 700)}})
		res := d.answered(t, file)
		if got := pieces(res); got != "1:alpha 2:beta" || res.GetExtent().GetTextUnread() {
			t.Errorf("pieces %q, extent %v", got, res.GetExtent())
		}
	})
	t.Run("a widget that the form does not list", func(t *testing.T) {
		orphan := text("orphan", "unlisted value", 700)
		orphan.Off = true
		check(t, d, page(orphan), "unlisted value", false)
	})
	t.Run("an empty field", func(t *testing.T) { check(t, d, page(text("a", "", 700)), "", false) })
}

// A password must not pass as a text, also where its flags are a reference to a number and not the number itself.
func TestFlagsThatAreAReference(t *testing.T) {
	d := start(t, driverBin, nil)
	file := pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
		flags := doc.Add("8192")
		w := doc.Field(p, 600, fmt.Sprintf("/FT /Tx /Ff %d 0 R /T (pw) /V (secret)", flags))
		return []int{w}, []int{w}
	})
	check(t, d, file, "page", true)
}

func TestButtonsAndLists(t *testing.T) {
	d := start(t, driverBin, nil)
	buttons := pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
		on := doc.Field(p, 600, "/FT /Btn /T (on) /V /Agreed /AS /Agreed "+doc.State("Agreed"))
		off := doc.Field(p, 580, "/FT /Btn /T (off) /V /Off /AS /Off "+doc.State("Refused"))
		radio := doc.Reserve()
		red := doc.Field(p, 500, fmt.Sprintf("/Parent %d 0 R /AS /Off %s", radio, doc.State("red")))
		green := doc.Field(p, 480, fmt.Sprintf("/Parent %d 0 R /AS /green %s", radio, doc.State("green")))
		doc.Set(radio, fmt.Sprintf("<< /FT /Btn /Ff 32768 /T (colour) /V /green /Kids [%d 0 R %d 0 R] >>", red, green))
		push := doc.Field(p, 400, "/FT /Btn /Ff 65536 /T (send) /MK << /CA (Send) >>")
		return []int{on, off, red, green, push}, []int{on, off, radio, push}
	})
	check(t, d, buttons, "page|Agreed|green", false)

	// A state that says no more than "on" is noise: a number, or yes. It is not marked as unread, hidden or not.
	states := []string{"Yes", "yes", "ON", "Off", "True", "false", "X", "Ja", "0", "17"}
	noise := pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
		var all []int
		for i, s := range states {
			all = append(all, doc.Field(p, 600-20*i, fmt.Sprintf("/FT /Btn /T (b%d) /V /%s /AS /%s %s", i, s, s, doc.State(s))))
		}
		all = append(all, doc.Field(p, 100, "/F 2 /FT /Btn /T (hidden) /V /Yes /AS /Yes "+doc.State("Yes")))
		all = append(all, doc.Field(p, 80, "/FT /Btn /T (sex) /V /male /AS /male "+doc.State("male")))
		all = append(all, doc.Field(p, 60, "/FT /Btn /T (code) /V /B2 /AS /B2 "+doc.State("B2")))
		return all, all
	})
	check(t, d, noise, "page|male|B2", false)

	lists := pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
		combo := doc.Field(p, 600, "/FT /Ch /Ff 131072 /T (country) /V (nl) /Opt [[(nl) (Netherlands)] [(be) (Belgium)]]")
		list := doc.Field(p, 500, "/FT /Ch /Ff 2097152 /T (many) /V [(one) (two)] /Opt [(one) (two) (three)]")
		typed := doc.Field(p, 400, "/FT /Ch /Ff 393216 /T (typed) /V (own words) /Opt [(one)]")
		none := doc.Field(p, 300, "/FT /Ch /T (none) /Opt [(unchosen)]")
		all := []int{combo, list, typed, none}
		return all, all
	})
	check(t, d, lists, "page|Netherlands|one|two|own words", false)
}

// What a reader does not see, and a password, are not returned; the answer says that something was left.
func TestWhatIsLeftUnread(t *testing.T) {
	d := start(t, driverBin, nil)
	with := func(entries, value string, shows bool) pdftest.Annot {
		a := text("kept-back", value, 600)
		a.Entries += " " + entries
		if shows {
			a.Shows = value
		}
		return a
	}
	seen := text("seen", "seen", 700)
	for name, tc := range map[string]struct {
		entries string
		shows   bool
	}{
		"password":                 {"/Ff 8192", false},
		"password with its own AP": {"/Ff 8192", true},
		"hidden":                   {"/F 2", true},
		"no view":                  {"/F 32", true},
	} {
		t.Run(name, func(t *testing.T) {
			check(t, d, page(seen, with(tc.entries, "secret", tc.shows)), "seen", true)
			// Nothing was there to leave.
			check(t, d, page(seen, with(tc.entries, "", tc.shows)), "seen", false)
		})
	}
	t.Run("a widget with no size", func(t *testing.T) {
		a := pdftest.Widget("point", "secret", [4]int{60, 600, 60, 600})
		check(t, d, page(seen, a), "seen", true)
	})
	t.Run("a password of the parent", func(t *testing.T) {
		file := pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
			field := doc.Reserve()
			widget := doc.Field(p, 600, fmt.Sprintf("/Parent %d 0 R", field))
			doc.Set(field, fmt.Sprintf("<< /FT /Tx /Ff 8192 /T (pw) /V (secret) /Kids [%d 0 R] >>", widget))
			return []int{widget}, []int{field}
		})
		check(t, d, file, "page", true)
	})
	t.Run("a password that the form does not list", func(t *testing.T) {
		a := with("/Ff 8192", "secret", false)
		a.Off = true
		check(t, d, page(seen, a), "seen", true)
	})
}

func TestNotesAndFreeText(t *testing.T) {
	d := start(t, driverBin, nil)
	note := func(entries string) []byte {
		return page(text("a", "value", 700), pdftest.Annot{Entries: entries, Rect: [4]int{300, 600, 500, 620}, Off: true})
	}
	check(t, d, note("/Subtype /FreeText /Contents (typed on the page)"), "value|typed on the page", false)
	check(t, d, note("/Subtype /FreeText /F 2 /Contents (secret)"), "value", true)
	check(t, d, note("/Subtype /Text /Contents (a sticky note)"), "value", true)
	check(t, d, note("/Subtype /Highlight /Contents (a remark)"), "value", true)
	check(t, d, note("/Subtype /Highlight"), "value", false)
	check(t, d, note("/Subtype /Link /Contents (a target)"), "value", false)
	stamp := pdftest.Annot{Entries: "/Subtype /Stamp", Rect: [4]int{300, 600, 500, 620}, Shows: "APPROVED", Off: true}
	check(t, d, page(text("a", "value", 700), stamp), "value", true)
}

// Some programs write a value on a widget that has no name of its own, and none on its field, which is the parent. PDFium takes
// such a widget for no field and does not look at what it holds. No widget here has an appearance.
func TestValuesOnAWidgetWithNoName(t *testing.T) {
	d := start(t, driverBin, nil)
	// family is a field with the flags and entries given, and a widget below it for each of the kids.
	family := func(field string, kids ...string) []byte {
		return pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
			parent := doc.Reserve()
			var widgets []int
			var refs strings.Builder
			for i, entries := range kids {
				w := doc.Field(p, 700-30*i, fmt.Sprintf("/F 4 /Parent %d 0 R %s", parent, entries))
				widgets = append(widgets, w)
				fmt.Fprintf(&refs, "%d 0 R ", w)
			}
			doc.Set(parent, fmt.Sprintf("<< /FT /Tx /T (field) %s /Kids [%s] >>", field, refs.String()))
			return widgets, []int{parent}
		})
	}
	for name, one := range map[string]struct {
		file   []byte
		want   string
		unread bool
	}{
		"one widget":                 {family("", "/V (number 1234.50) /Ff 0"), "page|number 1234.50", false},
		"high bytes":                 {family("", `/V (Caf\351 \374ber 12) /Ff 0`), "page|Café über 12", false},
		"several lines":              {family("", `/V (line 1\rline 2) /Ff 4096`), "page|line 1|line 2", false},
		"rich text beside the value": {family("", "/V (plain 7) /Ff 33554432 /RV (<body><p>rich 7</p></body>)"), "page|plain 7", false},
		"widgets of one field with values of their own": {family("", "/V (first 1)", "/V (second 2)", "", "/V (first 1)"), "page|first 1|second 2|first 1", false},
		"an empty value on the field":                   {family("/V ()", "/V (kid 3)"), "page|kid 3", false},
		"the field has another value":                   {family("/V (field 4)", "/V (kid 4)"), "page|field 4", false}, // drawn from the field
		"a password by the flags of the widget":         {family("", "/V (secret) /Ff 8192"), "page", true},
		"a password by the flags of the field":          {family("/Ff 8192", "/V (secret)"), "page", true},
		"a password field whose widget says no":         {family("/Ff 8192", "/V (secret) /Ff 0"), "page", true},
		"one widget of two is a password":               {family("", "/V (secret) /Ff 8192", "/V (open 5)"), "page|open 5", true},
		"a hidden widget":                               {family("", "/V (secret) /F 2"), "page", true},
		"flags of the widget that are not a number":     {family("", "/V (secret) /Ff (8192)"), "page", true},
	} {
		t.Run(name, func(t *testing.T) { check(t, d, one.file, one.want, one.unread) })
	}
}

// A form of XFA alone says only that it needs another reader: the answer says that something was left.
func TestAFormOfXFAIsSaidToBeUnread(t *testing.T) {
	d := start(t, driverBin, nil)
	var doc pdftest.Doc
	content := doc.Stream("", "")
	root := doc.Pages("<< >>", content)
	xfa := doc.Stream("", "<xdp:xdp xmlns:xdp=\"http://ns.adobe.com/xdp/\"></xdp:xdp>")
	// Pages takes the number of its tree first: the one after the content.
	doc.Set(root, fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R /NeedsRendering true /AcroForm << /Fields [] /XFA %d 0 R >> >>",
		content+1, xfa))
	check(t, d, doc.Bytes(root), "", true)
	// A file with no form and no annotation has nothing to leave.
	check(t, d, pdftest.Text("plain"), "plain", false)
}

func TestTheTextLimitHoldsForFields(t *testing.T) {
	d := start(t, driverBin, func(o *pdf.Options) { o.Limits.TextBytes = 1024 })
	res := d.answered(t, pdftest.SharedValue(100_000, 50))
	var total int
	for _, p := range res.GetPieces() {
		total += len(p.GetText())
	}
	if !res.GetExtent().GetTextCut() || total < 500 || total > 1024 {
		t.Errorf("%d bytes, extent %v", total, res.GetExtent())
	}
}

// Values take only what the text of all pages leaves of the text limit: a value on an early page never costs the text of a later
// one.
func TestValuesTakeNoPlaceOfPageText(t *testing.T) {
	// Two pages of 300 and 400 letters: with 128 for each piece, they leave 68 bytes of 1,024.
	first, second := strings.Repeat("a", 300), strings.Repeat("b", 400)
	file := func(values ...pdftest.Annot) []byte {
		return pdftest.Form("",
			pdftest.FormPage{Lines: []pdftest.Line{{X: 20, Y: 750, Text: first}}, Annots: values},
			pdftest.FormPage{Lines: []pdftest.Line{{X: 20, Y: 750, Text: second}}})
	}
	d := start(t, driverBin, func(o *pdf.Options) { o.Limits.TextBytes = 1024 })
	for name, tc := range map[string]struct {
		values []pdftest.Annot
		want   string
		cut    bool
	}{
		"none":                  {nil, "1:" + first + " 2:" + second, false},
		"what fits exactly":     {[]pdftest.Annot{text("a", strings.Repeat("v", 67), 700)}, "1:" + first + "\n" + strings.Repeat("v", 67) + " 2:" + second, false},
		"a value that is cut":   {[]pdftest.Annot{text("a", strings.Repeat("v", 200), 700)}, "1:" + first + "\n" + strings.Repeat("v", 67) + " 2:" + second, true},
		"no room for the later": {[]pdftest.Annot{text("a", strings.Repeat("v", 67), 700), text("b", "w", 600)}, "1:" + first + "\n" + strings.Repeat("v", 67) + " 2:" + second, true},
	} {
		t.Run(name, func(t *testing.T) {
			res := d.answered(t, file(tc.values...))
			if got := pieces(res); got != tc.want || res.GetExtent().GetTextCut() != tc.cut || res.GetExtent().GetTextUnread() {
				t.Errorf("pieces %q, extent %v; want %q, cut %v", got, res.GetExtent(), tc.want, tc.cut)
			}
		})
	}
}

// The bounds of the annotations of a file and of the options of a list are said in the answer.
func TestTheBoundsOfAnnotationsAndOptions(t *testing.T) {
	d := start(t, driverBin, nil)
	links := func(n int) []byte {
		return pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
			all := make([]int, 0, n+1)
			for range n {
				all = append(all, doc.Add("<< /Type /Annot /Subtype /Link /Rect [0 0 10 10] >>"))
			}
			w := doc.Field(p, 600, "/FT /Tx /T (last) /V (last)")
			return append(all, w), []int{w}
		})
	}
	check(t, d, links(49_999), "page|last", false)
	check(t, d, links(50_000), "page", true)

	options := func(n int) []byte {
		return pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
			var list strings.Builder
			for i := range n {
				fmt.Fprintf(&list, "(o%d) ", i)
			}
			w := doc.Field(p, 600, fmt.Sprintf("/FT /Ch /T (long) /V (o1) /Opt [%s]", list.String()))
			return []int{w}, []int{w}
		})
	}
	check(t, d, options(4096), "page|o1", false)
	check(t, d, options(4097), "page|o1", true)
}

// A form that takes more memory or time than there is costs its values, not the text of the pages, and the answer says so.
func TestThePageTextSurvivesTheForm(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		d := start(t, driverBin, nil)
		// The value alone is more than the 256 MiB that the module may have.
		check(t, d, pdftest.PackedValue(300<<20), "page", true)
		check(t, d, pdftest.PackedValue(5), "page|aaaaa", false)
	})
	t.Run("the reading of the form has a share of the time", func(t *testing.T) {
		d := start(t, driverBin, func(o *pdf.Options) { o.CPUTime = 3 * time.Second })
		// Thousands of choice lists, each with thousands of options: far more than 3 s of work.
		got, unread, _ := lines(t, d, pdftest.ChoiceFields(5000, 4096))
		if !strings.HasPrefix(got, "page|o4095|o4095") || !unread || strings.Count(got, "o4095") >= 5000 {
			t.Errorf("%d bytes of text, %d values, unread %v", len(got), strings.Count(got, "o4095"), unread)
		}
		// It stopped by itself: the child was not ended.
		if strings.Contains(d.logs.String(), "unfinished") {
			t.Errorf("the log: %s", d.logs.String())
		}
	})
}

// Forms that are made to hurt: each ends, within its limits, and the next good file works.
func TestHostileForms(t *testing.T) {
	d := start(t, driverBin, nil)
	for name, tc := range map[string]struct {
		file []byte
		// The outcomes that are right: a refusal, or "" for an answer.
		want []string
	}{
		"a field that holds itself":       {pdftest.FieldLoop(), []string{"", convert.ReasonSlow, convert.ReasonBound}},
		"parents that go round":           {pdftest.ParentLoop(), []string{""}},
		"a tree of fields 20,000 deep":    {pdftest.DeepFields(20_000), []string{""}},
		"more fields than are read":       {pdftest.ManyFields(10_001), []string{""}},
		"one value of 8 MB":               {pdftest.SharedValue(8<<20, 1), []string{"", convert.ReasonSlow, convert.ReasonBound}},
		"one value of 1 MB, 2,000 places": {pdftest.SharedValue(1<<20, 2000), []string{"", convert.ReasonSlow, convert.ReasonBound}},
	} {
		t.Run(name, func(t *testing.T) {
			began := time.Now()
			res, err := d.convert(t, tc.file)
			reason := ""
			if err != nil {
				_, reason = convert.Classify(err)
			}
			var total int
			for _, p := range res.GetPieces() {
				total += len(p.GetText())
			}
			t.Logf("%d bytes of file: %q, %d bytes of text, extent %v, %v", len(tc.file), reason, total, res.GetExtent(), time.Since(began))
			ok := false
			for _, w := range tc.want {
				ok = ok || w == reason
			}
			if !ok {
				t.Errorf("outcome %q (%v), want one of %q", reason, err, tc.want)
			}
			if total > 256<<10 || time.Since(began) > 30*time.Second {
				t.Errorf("a limit did not hold")
			}
			d.answered(t, pdftest.Text("still working"))
		})
	}
	t.Run("a tree that PDFium does not follow is said to be unread", func(t *testing.T) {
		for _, file := range [][]byte{pdftest.DeepFields(100), pdftest.ParentLoop()} {
			check(t, d, file, "page", true)
		}
		check(t, d, pdftest.DeepFields(10), "page|deep", false)
	})
	t.Run("the bound of fields", func(t *testing.T) {
		got, unread, _ := lines(t, d, pdftest.ManyFields(10_001))
		if got != "page" || !unread {
			t.Errorf("%d bytes, unread %v", len(got), unread)
		}
		got, unread, _ = lines(t, d, pdftest.ManyFields(2000))
		if !strings.Contains(got, "|v1999") || unread {
			t.Errorf("%d bytes, unread %v", len(got), unread)
		}
	})
}
