//go:build linux

package pdf_test

import (
	"strings"
	"testing"

	"atoom.id/convert/pdf/internal/pdftest"
)

// Soft hyphens are taken out of the page's text and of a field's value; one at the end of a line joins the word.
func TestSoftHyphens(t *testing.T) {
	d := start(t, driverBin, nil)
	// A line of the test file holds 100 characters: the soft hyphen ends the first one.
	head := strings.Repeat("a", 96) + " in"
	check(t, d, pdftest.Text(head+"\u00adcome so\u00adft, well-known"), strings.Repeat("a", 96)+" income soft, well-known", false)
	check(t, d, page(text("a", "hy\u00adphen", 700)), "hyphen", false)
	check(t, d, page(text("a", "hy\u00ad\rphen", 700)), "hyphen", false)
}
