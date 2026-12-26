package pdftest

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"strings"
	"sync"

	"atoom.id/convert/conformance"
)

// The pages of the conformance kit's cases of Draw (conformance.Drawable): made-up pictures, no file of a third party.

// The size of a page, in points, and of a picture of the tests, in pixels.
const (
	pageW, pageH = 612, 792
	pictureSide  = 100
	// bombSide is the side of a picture whose pixels alone pass the memory of the module under the default limits.
	bombSide = 20_000
	// HugeSide is the side of a page of some metres, in points.
	HugeSide = 14_400
)

// Gray adds a grey picture of w by h pixels, whose pixel at column x and row y from the top is at(x, y), and returns its number.
// entries are added to its dictionary, such as an SMask.
func (d *Doc) Gray(w, h int, at func(x, y int) byte, entries string) int {
	pix := make([]byte, 0, w*h)
	for y := range h {
		for x := range w {
			pix = append(pix, at(x, y))
		}
	}
	return d.Stream(fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 "+
		"/Filter /FlateDecode %s", w, h, entries), Deflate(pix))
}

// inSquare reports whether a pixel of a picture of the tests is in its dark square: the upper left, clear of the edges.
func inSquare(x, y int) bool {
	return x >= pictureSide/20 && x < pictureSide/4 && y >= pictureSide/20 && y < pictureSide/4
}

// Scan adds the picture of a scan: light, with a dark square in the upper left.
func (d *Doc) Scan() int {
	return d.Gray(pictureSide, pictureSide, func(x, y int) byte {
		if inSquare(x, y) {
			return 0
		}
		return 255
	}, "")
}

// BlackPicture is a FlateDecode stream of side by side black grey pixels, made without holding them.
var BlackPicture = sync.OnceValue(func() string {
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, zlib.BestSpeed)
	row := make([]byte, bombSide)
	for range bombSide {
		_, _ = w.Write(row)
	}
	_ = w.Close()
	return b.String()
})

// Leaf is one page of [Doc.Tree].
type Leaf struct {
	Box       string // the MediaBox, as "0 0 612 792"; "" is that
	Resources string // the dictionary; "" is empty
	Content   string
	Entries   string // further entries of the page, such as Rotate or Annots
}

// Tree makes the page tree and the catalog of the leaves and returns the catalog.
func (d *Doc) Tree(leaves []Leaf) int {
	tree := d.Reserve()
	kids := make([]string, len(leaves))
	for i, l := range leaves {
		box, resources := l.Box, l.Resources
		if box == "" {
			box = fmt.Sprintf("0 0 %d %d", pageW, pageH)
		}
		if resources == "" {
			resources = "<< >>"
		}
		content := d.Stream("/Filter /FlateDecode", Deflate([]byte(l.Content)))
		n := d.Add(fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [%s] /Contents %d 0 R /Resources %s %s >>",
			tree, box, content, resources, l.Entries))
		kids[i] = fmt.Sprintf("%d 0 R", n)
	}
	d.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(kids)))
	return d.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", tree))
}

// Image is the resources and the content of a page that draws the picture with the number n by the matrix.
func Image(n int, matrix string) (resources, content string) {
	return fmt.Sprintf("<< /XObject << /Im %d 0 R >> >>", n), "q " + matrix + " cm /Im Do Q\n"
}

// Full is the matrix that draws a picture over the whole page.
func Full() string { return fmt.Sprintf("%d 0 0 %d 0 0", pageW, pageH) }

// Pages makes a file of these pages (conformance.Drawable). The text of a page with a picture lies over it unseen.
func (files) Pages(pages []conformance.Page) ([]byte, error) {
	var d Doc
	font := d.Helvetica()
	scan := 0 // one picture serves every page that shows a scan
	scanned := func() int {
		if scan == 0 {
			scan = d.Scan()
		}
		return scan
	}
	leaves := make([]Leaf, 0, len(pages))
	for _, p := range pages {
		var l Leaf
		var pictures []string
		content := ""
		picture := func(n int, matrix string) {
			name := fmt.Sprintf("Im%d", len(pictures))
			pictures = append(pictures, fmt.Sprintf("/%s %d 0 R", name, n))
			content += "q " + matrix + " cm /" + name + " Do Q\n"
		}
		switch p.Kind {
		case conformance.PageText:
		case conformance.PageScan:
			picture(scanned(), Full())
		case conformance.PageLines:
			content += "2 w 30 396 m 580 396 l S\n"
		case conformance.PageLogo:
			picture(d.Gray(8, 8, func(int, int) byte { return 64 }, ""), fmt.Sprintf("%d 0 0 %d %d %d",
				pageW/4, pageH/4, pageW/20, pageH*70/100))
		case conformance.PageRotated:
			// The page is stored lying down and turned upright by the reader: the picture's top is at its left.
			l.Box, l.Entries = fmt.Sprintf("0 0 %d %d", pageH, pageW), "/Rotate 90"
			picture(scanned(), fmt.Sprintf("0 %d -%d 0 %d 0", pageW, pageH, pageH))
		case conformance.PageStamped:
			picture(scanned(), Full())
			ap := d.Stream("/Type /XObject /Subtype /Form /BBox [0 0 10 10] /Resources << >>", "0 g 0 0 10 10 re f")
			stamp := d.Add(fmt.Sprintf("<< /Type /Annot /Subtype /Stamp /F 4 /Rect [%d %d %d %d] /AP << /N %d 0 R >> >>",
				pageW*75/100, pageH*5/100, pageW*95/100, pageH*25/100, ap))
			l.Entries = fmt.Sprintf("/Annots [%d 0 R]", stamp)
		case conformance.PageTransparent:
			// Black everywhere, and opaque in the square alone: white is behind the rest.
			mask := d.Gray(pictureSide, pictureSide, func(x, y int) byte {
				if inSquare(x, y) {
					return 255
				}
				return 0
			}, "")
			picture(d.Gray(pictureSide, pictureSide, func(int, int) byte { return 0 }, fmt.Sprintf("/SMask %d 0 R", mask)), Full())
		case conformance.PageWhite:
			picture(d.Gray(pictureSide, pictureSide, func(int, int) byte { return 255 }, ""), Full())
		case conformance.PageJunk:
			picture(d.Stream("/Type /XObject /Subtype /Image /Width 100 /Height 100 /ColorSpace /DeviceGray /BitsPerComponent 8 "+
				"/Filter /DCTDecode", "\xff\xd8\xff\xe0 no picture at all"), Full())
		case conformance.PageHuge:
			l.Box = fmt.Sprintf("0 0 %d %d", HugeSide, HugeSide)
			picture(scanned(), fmt.Sprintf("%d 0 0 %d 0 0", HugeSide, HugeSide))
		case conformance.PageBomb:
			picture(d.Stream(fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray "+
				"/BitsPerComponent 8 /Filter /FlateDecode", bombSide, bombSide), BlackPicture()), Full())
		default:
			return nil, nil
		}
		if p.Text != "" {
			unseen := ""
			if len(pictures) > 0 {
				unseen = "3 Tr "
			}
			content += "BT /F1 10 Tf " + unseen + "20 750 Td (" + p.Text + ") Tj ET\n"
		}
		l.Content = content
		l.Resources = fmt.Sprintf("<< /Font << /F1 %d 0 R >> /XObject << %s >> >>", font, strings.Join(pictures, " "))
		leaves = append(leaves, l)
	}
	return d.Bytes(d.Tree(leaves)), nil
}
