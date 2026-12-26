package pdf

// The engine of the driver. The WebAssembly module of PDFium comes inside go-pdfium and states no version of its own, so the version
// is written here; a test holds the module of go-pdfium to the digest that belongs to it, so a new module cannot pass unnoticed.
const (
	engineName = "pdfium"
	// PDFiumVersion is the PDFium source of the module inside go-pdfium [goPDFiumVersion]: the branch chromium/8111, as go-pdfium
	// states it (NATIVE_VS_WEBASSEMBLY.md).
	PDFiumVersion = "chromium/8111"
	// goPDFiumVersion and wazeroVersion are the versions of the go.mod; a test holds them to it.
	goPDFiumVersion = "1.22.0"
	wazeroVersion   = "1.12.0"
	// rulesVersion is the version of the driver's own rules: raise it when a file can give another text, another refusal or other
	// marks than before with the same engine. 3: a drawn text of a field with no value is marked; 4: the pages that are pictures
	// are marked.
	rulesVersion = "4"
)

// build is the build of every answer.
const build = "pdfium/" + PDFiumVersion + " go-pdfium/" + goPDFiumVersion + " wazero/" + wazeroVersion + " rules/" + rulesVersion

// MediaType is the one media type the driver reads.
const MediaType = "application/pdf"
