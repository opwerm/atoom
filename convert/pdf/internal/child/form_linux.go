//go:build linux

package child

// What a page shows in annotations is not in PDFium's text of the page: the values of the fields of a form, and free text. They are
// read here, from the dictionaries of the file, and nothing is flattened into the page. No action of the file runs: of the calls
// that show a form, only the two around PDFium's view of a page are made, and those only for a widget that the form does not list.
// The same judgement says which widgets are taken out of a page before it is drawn (conceal).

import (
	"bufio"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/structs"
	"golang.org/x/sys/unix"

	"atoom.id/convert"
	"atoom.id/convert/pdf/internal/wire"
)

// The bounds of the annotations of one file. A page that would pass one has none of its annotations (maxAnnots) or none of its
// fields (maxFields) read, and the answer says that text was left unread.
const (
	maxAnnots  = 50_000 // the annotations that are looked at, links among them
	maxFields  = 10_000 // the widgets of fields that are read
	maxOptions = 4_096  // the options of one choice list that are looked at
)

// The flags of a field that are asked here (the bits of /Ff).
const (
	passwordField enums.FPDF_FORMFLAG = 1 << 13
	radioButton   int64               = 1 << 15
	pushButton    int64               = 1 << 16
)

// hiddenAnnot are the flags of an annotation that a reader does not see on the page.
const hiddenAnnot = enums.FPDF_ANNOT_FLAG_HIDDEN | enums.FPDF_ANNOT_FLAG_NOVIEW

// annotations is the reading of the annotations of one file.
type annotations struct {
	inst pdfium.Pdfium
	doc  references.FPDF_DOCUMENT
	form references.FPDF_FORMHANDLE // made at the first page with a widget

	looked, fields int
	// reading is the index of the page whose annotations are being read, and blank the widgets with no value whose appearance is
	// looked at when every value is sent (lookAtDrawings).
	reading int
	blank   []widgetAt
	// unread says that the file holds, or may hold, text that was left unread on purpose.
	unread bool
	// stop says that the time of this reading is used up (share); stopped that it has said so.
	stop    func() bool
	stopped bool
}

// over reports whether the reading has to end here, with what it has: the answer then says that text was left unread.
func (a *annotations) over() bool {
	if !a.stopped && a.stop != nil && a.stop() {
		a.stopped, a.unread = true, true
	}
	return a.stopped
}

// share is the bound of the reading of annotations: half of what the page text has left of the child's wall time and of its CPU
// time, so that the answer is written well before the driver or the kernel ends the child. A limit of 0 is none.
func share(wall, cpu time.Duration, began time.Time) func() bool {
	now, used := time.Now(), cpuTime()
	wallEnd := now.Add((wall - now.Sub(began)) / 2)
	cpuEnd := used + (cpu-used)/2
	return func() bool {
		return wall > 0 && !time.Now().Before(wallEnd) || cpu > 0 && cpuTime() >= cpuEnd
	}
}

// cpuTime is the CPU time that this process has used.
func cpuTime() time.Duration {
	var u unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &u) != nil {
		return 0
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// annotate writes a record with what the annotations show for each of the pages that has any text of them, at most room bytes in
// all. It runs after the text of every page is written and sent: whatever happens here, that text is in the driver's hands.
// It returns the exit status, and in cut that text was left out at a limit.
func annotate(c Config, a *annotations, out *bufio.Writer, pages []int, room uint64, exhausted func() bool) (cut bool, status int) {
	// A form of XFA alone is drawn by a program of its own, which nothing here runs: its pages say only that.
	kind, err := a.inst.FPDF_GetFormType(&requests.FPDF_GetFormType{Document: a.doc})
	if err != nil {
		return false, failure(err)
	}
	a.unread = kind.FormType == enums.FPDF_FORMTYPE_XFA_FULL
	var kept uint64
	for _, i := range pages {
		if cut || a.over() {
			break
		}
		text, more, err := a.shown(i, room)
		if err != nil {
			if code := failure(err); code == wire.ExitTrap {
				return false, code
			}
			a.unread = true
			continue
		}
		if exhausted() {
			return false, wire.ExitMemory
		}
		cut = more
		text = convert.Clean(unhyphen(text))
		if strings.TrimSpace(text) == "" {
			continue
		}
		if wire.Write(out, wire.Record{Kind: wire.Note, A: uint32(i + 1), B: uint32(len(text)), Text: []byte(text)}) != nil || out.Flush() != nil { //nolint:gosec // bounded
			return false, wire.ExitSetup
		}
		room -= min(uint64(len(text)), room)
		kept += uint64(len(text)) + convert.PieceBytes
		cut = cut || kept > c.TextBytes
	}
	return cut, wire.ExitOK
}

// shown loads the page i again and gives what its annotations show.
func (a *annotations) shown(i int, room uint64) (text string, more bool, err error) {
	loaded, err := a.inst.FPDF_LoadPage(&requests.FPDF_LoadPage{Document: a.doc, Index: i})
	if err != nil {
		return "", false, err
	}
	defer func() { _, _ = a.inst.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: loaded.Page}) }()
	a.reading = i
	return a.page(loaded.Page, room)
}

// note is the text of one annotation and where it is on the page.
type note struct {
	top, left float32
	text      string
}

// notes collects the texts of one page, at most room bytes of them.
type notes struct {
	all  []note
	size uint64
	room uint64
	more bool
}

func (n *notes) add(at structs.FPDF_FS_RECTF, text string) {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if n.more || strings.TrimSpace(text) == "" {
		return
	}
	// Each text takes a line feed besides its own bytes.
	if left := n.room - n.size; uint64(len(text))+1 > left {
		n.more = true
		if left < 2 {
			return
		}
		cut := int(left - 1) //nolint:gosec // below len(text)
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
	}
	n.size += uint64(len(text)) + 1
	n.all = append(n.all, note{top: max(at.Top, at.Bottom), left: min(at.Left, at.Right), text: text})
}

// text is the collected texts as lines, from the top of the page to its foot and from left to right.
func (n *notes) text() string {
	slices.SortStableFunc(n.all, func(a, b note) int {
		switch {
		case a.top > b.top:
			return -1
		case a.top < b.top:
			return 1
		case a.left < b.left:
			return -1
		case a.left > b.left:
			return 1
		}
		return 0
	})
	lines := make([]string, len(n.all))
	for i, one := range n.all {
		lines[i] = one.text
	}
	return strings.Join(lines, "\n")
}

// benign reports an error by which go-pdfium says that PDFium gave no result. Every other error is the module's: it stopped.
func benign(err error) bool { return strings.HasPrefix(err.Error(), "could not ") }

// page is the text of the annotations of a loaded page, at most room bytes of it. more says that there is more.
func (a *annotations) page(page references.FPDF_PAGE, room uint64) (text string, more bool, err error) {
	ref := requests.Page{ByReference: &page}
	count, err := a.inst.FPDFPage_GetAnnotCount(&requests.FPDFPage_GetAnnotCount{Page: ref})
	if err != nil {
		return "", false, err
	}
	if count.Count <= 0 {
		return "", false, nil
	}
	if count.Count > maxAnnots-a.looked {
		a.unread = true
		return "", false, nil
	}
	a.looked += count.Count
	found := &notes{room: room}
	var widgets []int
	for i := range count.Count {
		if a.over() {
			break
		}
		if err := a.annot(ref, i, func(an references.FPDF_ANNOTATION, subtype enums.FPDF_ANNOTATION_SUBTYPE) error {
			if subtype == enums.FPDF_ANNOT_SUBTYPE_WIDGET {
				widgets = append(widgets, i)
				return nil
			}
			return a.other(an, subtype, found)
		}); err != nil {
			return "", false, err
		}
	}
	if err := a.widgets(ref, widgets, found); err != nil {
		return "", false, err
	}
	return found.text(), found.more, nil
}

// annot gives the annotation i of the page to read, and closes it.
func (a *annotations) annot(page requests.Page, i int, read func(references.FPDF_ANNOTATION, enums.FPDF_ANNOTATION_SUBTYPE) error) error {
	got, err := a.inst.FPDFPage_GetAnnot(&requests.FPDFPage_GetAnnot{Page: page, Index: i})
	if err != nil {
		if benign(err) {
			a.unread = true
			return nil
		}
		return err
	}
	defer func() {
		_, _ = a.inst.FPDFPage_CloseAnnot(&requests.FPDFPage_CloseAnnot{Annotation: got.Annotation})
	}()
	subtype, err := a.inst.FPDFAnnot_GetSubtype(&requests.FPDFAnnot_GetSubtype{Annotation: got.Annotation})
	if err != nil {
		return err
	}
	return read(got.Annotation, subtype.Subtype)
}

// has reports whether the entry key of the annotation holds a text.
func (a *annotations) has(an references.FPDF_ANNOTATION, key string) (bool, error) {
	v, err := a.inst.FPDFAnnot_GetStringValue(&requests.FPDFAnnot_GetStringValue{Annotation: an, Key: key})
	if err != nil {
		if benign(err) {
			return false, nil
		}
		return false, err
	}
	return v.Value != "", nil
}

func (a *annotations) hidden(an references.FPDF_ANNOTATION) (hidden bool, at structs.FPDF_FS_RECTF, err error) {
	flags, err := a.inst.FPDFAnnot_GetFlags(&requests.FPDFAnnot_GetFlags{Annotation: an})
	if err != nil {
		return false, at, err
	}
	rect, err := a.inst.FPDFAnnot_GetRect(&requests.FPDFAnnot_GetRect{Annotation: an})
	if err != nil {
		if benign(err) {
			return true, at, nil // no place on the page
		}
		return false, at, err
	}
	at = rect.Rect
	return flags.Flags&hiddenAnnot != 0 || at.Left == at.Right || at.Top == at.Bottom, at, nil
}

// other reads an annotation that is no widget. Free text is on the page. What a comment or a note says is not: it is left unread.
func (a *annotations) other(an references.FPDF_ANNOTATION, subtype enums.FPDF_ANNOTATION_SUBTYPE, found *notes) error {
	switch subtype {
	case enums.FPDF_ANNOT_SUBTYPE_LINK, enums.FPDF_ANNOT_SUBTYPE_POPUP:
		// A link holds a target; a popup shows the text of the comment it belongs to.
		return nil
	case enums.FPDF_ANNOT_SUBTYPE_FREETEXT:
		hidden, at, err := a.hidden(an)
		if err != nil {
			return err
		}
		v, err := a.inst.FPDFAnnot_GetStringValue(&requests.FPDFAnnot_GetStringValue{Annotation: an, Key: "Contents"})
		if err != nil {
			if benign(err) {
				return nil
			}
			return err
		}
		if hidden {
			a.unread = a.unread || v.Value != ""
			return nil
		}
		found.add(at, v.Value)
		return nil
	}
	if a.unread {
		return nil // nothing more to learn
	}
	// A stamp can show words that only its drawing holds.
	if subtype == enums.FPDF_ANNOT_SUBTYPE_STAMP {
		drawn, err := a.inst.FPDFAnnot_HasKey(&requests.FPDFAnnot_HasKey{Annotation: an, Key: "AP"})
		if err != nil {
			return err
		}
		if drawn.HasKey {
			a.unread = true
			return nil
		}
	}
	said, err := a.has(an, "Contents")
	a.unread = said
	return err
}

// widgets reads the widgets of a form at the places widgets of the page's annotations.
func (a *annotations) widgets(page requests.Page, widgets []int, found *notes) error {
	if len(widgets) == 0 || found.more {
		return nil
	}
	if len(widgets) > maxFields-a.fields {
		a.unread = true
		return nil
	}
	a.fields += len(widgets)
	// PDFium's view of the page (FORM_OnAfterLoadPage) is made only when the form does not find a widget: one that it does not
	// list. The view draws every field that has no appearance, which takes many times as long as reading it.
	shown := false
	for _, i := range widgets {
		if found.more || a.over() {
			break
		}
		if err := a.annot(page, i, func(an references.FPDF_ANNOTATION, _ enums.FPDF_ANNOTATION_SUBTYPE) error {
			f, secret, err := a.judge(page, an, &shown, false)
			if err != nil {
				return err
			}
			blank, err := a.widget(an, f, secret, found)
			if blank {
				a.blank = append(a.blank, widgetAt{a.reading, i})
			}
			return err
		}); err != nil {
			return err
		}
	}
	if !shown {
		return nil
	}
	_, err := a.inst.FORM_OnBeforeClosePage(&requests.FORM_OnBeforeClosePage{Page: page, FormHandle: a.form})
	return err
}

// judge says what the field of a widget is, and whether the widget holds what no answer may show: the value of a password field,
// or a value of a field that nothing can tell from one. It decides for the text and for the pictures alike. drawn says that it
// decides for a picture: PDFium draws a widget by the flags of the field that lists it, also where the widget does not name that
// field as its parent, so the form is asked about every widget then.
func (a *annotations) judge(page requests.Page, an references.FPDF_ANNOTATION, shown *bool, drawn bool) (f field, secret bool, err error) {
	f, ok, err := a.own(an)
	if err != nil {
		return f, false, err
	}
	if !ok || drawn {
		listed, err := a.ofForm(page, an, shown)
		if err != nil {
			return f, false, err
		}
		if ok {
			f.password = f.password || listed.password
		} else {
			f = listed
		}
	}
	if f.password || f.kind != enums.FPDF_FORMFIELD_TYPE_UNKNOWN {
		return f, f.password, nil
	}
	secret, err = a.holds(an)
	return f, secret, err
}

// conceal takes out of a loaded page, in memory alone, every widget that judge calls secret, so that neither PDFium's drawing of
// the annotations nor its drawing of the form shows it. ok is false where the widgets of the page cannot all be judged, or one of
// them cannot be taken out: the page is then not to be drawn. An error is the module's.
func (a *annotations) conceal(page references.FPDF_PAGE) (ok bool, err error) {
	ref := requests.Page{ByReference: &page}
	count, err := a.inst.FPDFPage_GetAnnotCount(&requests.FPDFPage_GetAnnotCount{Page: ref})
	if err != nil {
		return false, err
	}
	if count.Count > maxAnnots {
		return false, nil
	}
	secret, all, err := a.secrets(ref, count.Count)
	if err != nil || !all {
		return false, err
	}
	// From the last, so that the numbers of those before stay.
	for _, i := range slices.Backward(secret) {
		if _, err := a.inst.FPDFPage_RemoveAnnot(&requests.FPDFPage_RemoveAnnot{Page: ref, Index: i}); err != nil {
			return false, err
		}
	}
	return true, nil
}

// secrets are the numbers of the annotations of a page that are not to be drawn, rising. all is false where the page holds more
// widgets than are judged. The form that it opens to judge them is closed again: the drawing opens one of its own.
func (a *annotations) secrets(page requests.Page, count int) (out []int, all bool, err error) {
	shown := false
	defer func() {
		if a.form == "" {
			return
		}
		if shown {
			if _, cerr := a.inst.FORM_OnBeforeClosePage(&requests.FORM_OnBeforeClosePage{Page: page, FormHandle: a.form}); cerr != nil && err == nil {
				err = cerr
			}
		}
		if _, cerr := a.inst.FPDFDOC_ExitFormFillEnvironment(&requests.FPDFDOC_ExitFormFillEnvironment{FormHandle: a.form}); cerr != nil && err == nil {
			err = cerr
		}
		a.form = ""
	}()
	widgets := 0
	for i := range count {
		secret, read := false, false
		err := a.annot(page, i, func(an references.FPDF_ANNOTATION, subtype enums.FPDF_ANNOTATION_SUBTYPE) error {
			read = true
			if subtype != enums.FPDF_ANNOT_SUBTYPE_WIDGET {
				return nil
			}
			if widgets++; widgets > maxFields {
				return nil
			}
			f, hide, err := a.judge(page, an, &shown, true)
			// A widget of no field that PDFium finds is not drawn either, with a value or without: nothing says what its drawing is.
			secret = hide || f.kind == enums.FPDF_FORMFIELD_TYPE_UNKNOWN
			return err
		})
		if err != nil {
			if !benign(err) {
				return nil, false, err
			}
			secret = true // what cannot be judged is not drawn
		}
		if widgets > maxFields {
			return nil, false, nil
		}
		// An entry that PDFium gives no annotation for is not judged either.
		if secret || !read {
			out = append(out, i)
		}
	}
	return out, true, nil
}

// field is what is known of a widget's field.
type field struct {
	kind     enums.FPDF_FORMFIELD_TYPE // unknown when nothing says
	password bool
	own      bool // the widget's dictionary is the whole field
}

// own reads the field from the widget's own dictionary. That is enough for a widget with a type and no parent, as most are, unless
// it is a choice list: nothing of it is inherited. PDFium's form is not asked then: it finds a field by going through the names of
// all fields, so that the reading of a large form would grow with the square of its size.
func (a *annotations) own(an references.FPDF_ANNOTATION) (f field, ok bool, err error) {
	parent, err := a.inst.FPDFAnnot_HasKey(&requests.FPDFAnnot_HasKey{Annotation: an, Key: "Parent"})
	if err != nil || parent.HasKey {
		return f, false, err
	}
	kind, err := a.inst.FPDFAnnot_GetStringValue(&requests.FPDFAnnot_GetStringValue{Annotation: an, Key: "FT"})
	if err != nil {
		if benign(err) {
			return f, false, nil
		}
		return f, false, err
	}
	var flags int64
	there, err := a.inst.FPDFAnnot_HasKey(&requests.FPDFAnnot_HasKey{Annotation: an, Key: "Ff"})
	if err != nil {
		return f, false, err
	}
	if there.HasKey {
		// Flags that are not a number here (as a reference to one) are left to the form: a password must not pass as a text.
		n, err := a.inst.FPDFAnnot_GetNumberValue(&requests.FPDFAnnot_GetNumberValue{Annotation: an, Key: "Ff"})
		if err != nil {
			if benign(err) {
				return f, false, nil
			}
			return f, false, err
		}
		flags = int64(n.Value)
	}
	f.own = true
	switch kind.Value {
	case "Tx":
		f.kind, f.password = enums.FPDF_FORMFIELD_TYPE_TEXTFIELD, flags&int64(passwordField) != 0
	case "Btn":
		switch {
		case flags&pushButton != 0:
			f.kind = enums.FPDF_FORMFIELD_TYPE_PUSHBUTTON
		case flags&radioButton != 0:
			f.kind = enums.FPDF_FORMFIELD_TYPE_RADIOBUTTON
		default:
			f.kind = enums.FPDF_FORMFIELD_TYPE_CHECKBOX
		}
	case "Sig":
		f.kind = enums.FPDF_FORMFIELD_TYPE_SIGNATURE
	default:
		return field{}, false, nil
	}
	return f, true, nil
}

// ofForm asks PDFium's form for the field of a widget, as for one that takes something from a parent.
func (a *annotations) ofForm(page requests.Page, an references.FPDF_ANNOTATION, shown *bool) (field, error) {
	var f field
	if a.form == "" {
		env, err := a.inst.FPDFDOC_InitFormFillEnvironment(&requests.FPDFDOC_InitFormFillEnvironment{Document: a.doc, FormFillInfo: noScreen()})
		if err != nil {
			if benign(err) {
				return f, nil
			}
			return f, err
		}
		a.form = env.FormHandle
	}
	kind, err := a.kind(an)
	if err != nil {
		return f, err
	}
	if kind == enums.FPDF_FORMFIELD_TYPE_UNKNOWN && !*shown {
		holds, err := a.holds(an)
		if err != nil || !holds {
			return f, err
		}
		if _, err := a.inst.FORM_OnAfterLoadPage(&requests.FORM_OnAfterLoadPage{Page: page, FormHandle: a.form}); err != nil {
			return f, err
		}
		*shown = true
		if kind, err = a.kind(an); err != nil {
			return f, err
		}
	}
	f.kind = kind
	if kind == enums.FPDF_FORMFIELD_TYPE_TEXTFIELD {
		flags, err := a.inst.FPDFAnnot_GetFormFieldFlags(&requests.FPDFAnnot_GetFormFieldFlags{FormHandle: a.form, Annotation: an})
		if err != nil {
			return f, err
		}
		f.password = flags.Flags&passwordField != 0
		if !f.password {
			if f.password, err = a.ownPassword(an); err != nil {
				return f, err
			}
		}
	}
	return f, nil
}

// ownPassword reports whether the widget's own dictionary says that it is a password. A widget that is no field of its own may
// hold flags and a value that PDFium's form does not look at.
func (a *annotations) ownPassword(an references.FPDF_ANNOTATION) (bool, error) {
	there, err := a.inst.FPDFAnnot_HasKey(&requests.FPDFAnnot_HasKey{Annotation: an, Key: "Ff"})
	if err != nil || !there.HasKey {
		return false, err
	}
	n, err := a.inst.FPDFAnnot_GetNumberValue(&requests.FPDFAnnot_GetNumberValue{Annotation: an, Key: "Ff"})
	if err != nil {
		if benign(err) {
			return true, nil // flags that cannot be read here: a password must not pass as a text
		}
		return false, err
	}
	return int64(n.Value)&int64(passwordField) != 0, nil
}

// kind is the type of the widget's field, or unknown when PDFium finds none.
func (a *annotations) kind(an references.FPDF_ANNOTATION) (enums.FPDF_FORMFIELD_TYPE, error) {
	got, err := a.inst.FPDFAnnot_GetFormFieldType(&requests.FPDFAnnot_GetFormFieldType{FormHandle: a.form, Annotation: an})
	if err != nil {
		if benign(err) {
			return enums.FPDF_FORMFIELD_TYPE_UNKNOWN, nil
		}
		return 0, err
	}
	return max(got.FormFieldType, enums.FPDF_FORMFIELD_TYPE_UNKNOWN), nil
}

// holds reports whether a widget may have a value: one of its own, or that of a parent.
func (a *annotations) holds(an references.FPDF_ANNOTATION) (bool, error) {
	for _, key := range []string{"V", "Parent"} {
		there, err := a.inst.FPDFAnnot_HasKey(&requests.FPDFAnnot_HasKey{Annotation: an, Key: key})
		if err != nil || there.HasKey {
			return err == nil, err
		}
	}
	return false, nil
}

// widget reads one widget of the field f, which judge has judged. blank says that it is a text field or a drop-down that is seen, has no value and has an
// appearance, which may show a text all the same.
func (a *annotations) widget(an references.FPDF_ANNOTATION, f field, secret bool, found *notes) (blank bool, err error) {
	switch f.kind {
	case enums.FPDF_FORMFIELD_TYPE_UNKNOWN:
		// No field that PDFium can find, as below a tree that goes round or is deeper than it follows: what it holds cannot be
		// told from a password.
		a.unread = a.unread || secret
		return false, nil
	case enums.FPDF_FORMFIELD_TYPE_PUSHBUTTON:
		return false, nil // a button holds no value
	case enums.FPDF_FORMFIELD_TYPE_SIGNATURE:
		// What a signature shows is only in its drawing.
		drawn, err := a.inst.FPDFAnnot_HasKey(&requests.FPDFAnnot_HasKey{Annotation: an, Key: "AP"})
		if err != nil {
			return false, err
		}
		a.unread = a.unread || drawn.HasKey
		return false, nil
	}
	hidden, at, err := a.hidden(an)
	if err != nil {
		return false, err
	}
	keep := !hidden && !secret
	if !keep && a.unread {
		return false, nil // nothing to keep, and nothing more to learn
	}
	values, err := a.values(an, f)
	if err != nil {
		return false, err
	}
	blank = true
	for _, v := range values {
		blank = blank && strings.TrimSpace(v) == ""
		if !keep {
			a.unread = a.unread || v != ""
			continue
		}
		found.add(at, v)
	}
	typed := f.kind == enums.FPDF_FORMFIELD_TYPE_TEXTFIELD || f.kind == enums.FPDF_FORMFIELD_TYPE_COMBOBOX
	if !keep || !blank || !typed || a.unread {
		return false, nil
	}
	drawn, err := a.inst.FPDFAnnot_HasKey(&requests.FPDFAnnot_HasKey{Annotation: an, Key: "AP"})
	if err != nil {
		return false, err
	}
	return drawn.HasKey, nil
}

// saysSomething reports whether the name of a button's state is a word of its own, as "male", and not only a sign that the button is
// on or off: a number, or yes, no more. Those are noise to whoever searches the text.
func saysSomething(state string) bool {
	switch strings.ToLower(state) {
	case "", "yes", "on", "off", "true", "false", "x", "ja":
		return false
	}
	return strings.ContainsFunc(state, func(r rune) bool { return !unicode.IsDigit(r) })
}

// values are what a widget shows of its field: the text, the chosen options of a list, or the name of the state of a button that
// is on, where that name says something.
func (a *annotations) values(an references.FPDF_ANNOTATION, f field) ([]string, error) {
	switch f.kind {
	case enums.FPDF_FORMFIELD_TYPE_CHECKBOX, enums.FPDF_FORMFIELD_TYPE_RADIOBUTTON:
		// The state that the widget shows (/AS) names its appearance: "Off", or the name of the state that is on.
		v, err := a.inst.FPDFAnnot_GetStringValue(&requests.FPDFAnnot_GetStringValue{Annotation: an, Key: "AS"})
		if err != nil {
			if benign(err) {
				return nil, nil
			}
			return nil, err
		}
		if !saysSomething(v.Value) {
			return nil, nil
		}
		return []string{v.Value}, nil
	case enums.FPDF_FORMFIELD_TYPE_COMBOBOX, enums.FPDF_FORMFIELD_TYPE_LISTBOX:
		chosen, err := a.chosen(an)
		if err != nil || len(chosen) > 0 {
			return chosen, err
		}
		// A list that can be typed in holds a value that is none of its options.
	}
	if !f.own {
		v, err := a.inst.FPDFAnnot_GetFormFieldValue(&requests.FPDFAnnot_GetFormFieldValue{FormHandle: a.form, Annotation: an})
		if err != nil && !benign(err) {
			return nil, err
		}
		if err == nil && v.FormFieldValue != "" {
			return []string{v.FormFieldValue}, nil
		}
		// A widget with no name of its own is no field to PDFium, which then does not look at what it holds. Some programs write
		// the value there and none on the field: it is taken where the field has none.
	}
	v, err := a.inst.FPDFAnnot_GetStringValue(&requests.FPDFAnnot_GetStringValue{Annotation: an, Key: "V"})
	if err != nil {
		if benign(err) {
			return nil, nil
		}
		return nil, err
	}
	return []string{v.Value}, nil
}

// chosen are the labels of the options of a choice list that are selected.
func (a *annotations) chosen(an references.FPDF_ANNOTATION) ([]string, error) {
	count, err := a.inst.FPDFAnnot_GetOptionCount(&requests.FPDFAnnot_GetOptionCount{FormHandle: a.form, Annotation: an})
	if err != nil {
		if benign(err) {
			return nil, nil
		}
		return nil, err
	}
	n := count.OptionCount
	if n > maxOptions {
		n, a.unread = maxOptions, true
	}
	var out []string
	for i := range n {
		if a.over() {
			break
		}
		on, err := a.inst.FPDFAnnot_IsOptionSelected(&requests.FPDFAnnot_IsOptionSelected{FormHandle: a.form, Annotation: an, Index: i})
		if err != nil {
			return nil, err
		}
		if !on.IsOptionSelected {
			continue
		}
		label, err := a.inst.FPDFAnnot_GetOptionLabel(&requests.FPDFAnnot_GetOptionLabel{FormHandle: a.form, Annotation: an, Index: i})
		if err != nil {
			if benign(err) {
				continue
			}
			return nil, err
		}
		out = append(out, label.OptionLabel)
	}
	return out, nil
}

// noScreen is what PDFium asks of a program that shows a form: this one shows nothing, keeps no time and follows no action.
func noScreen() structs.FPDF_FORMFILLINFO {
	return structs.FPDF_FORMFILLINFO{
		FFI_Invalidate:         func(references.FPDF_PAGE, float64, float64, float64, float64) {},
		FFI_OutputSelectedRect: func(references.FPDF_PAGE, float64, float64, float64, float64) {},
		FFI_SetCursor:          func(enums.FXCT) {},
		FFI_SetTimer:           func(int, func(int)) int { return 0 },
		FFI_KillTimer:          func(int) {},
		FFI_GetLocalTime:       func() structs.FPDF_SYSTEMTIME { return structs.FPDF_SYSTEMTIME{} },
		FFI_OnChange:           func() {},
		FFI_GetPage:            func(references.FPDF_DOCUMENT, int) *references.FPDF_PAGE { return nil },
		FFI_GetCurrentPage:     func(references.FPDF_DOCUMENT) *references.FPDF_PAGE { return nil },
		FFI_GetRotation:        func(references.FPDF_PAGE) enums.FPDF_PAGE_ROTATION { return enums.FPDF_PAGE_ROTATION_NONE },
		FFI_ExecuteNamedAction: func(string) {},
		FFI_SetTextFieldFocus:  func(string, bool) {},
		FFI_DoURIAction:        func(string) {},
		FFI_DoGoToAction:       func(int, enums.FPDF_ZOOM_MODE, []float32) {},
	}
}
