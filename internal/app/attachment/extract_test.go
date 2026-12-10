package attachment

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

func buildZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestExtractTextPlain(t *testing.T) {
	kind, text := ExtractText("audit.log", "text/plain", []byte("line1\nline2"))
	if kind != "text" || !strings.Contains(text, "line2") {
		t.Fatalf("plain text: kind=%q text=%q", kind, text)
	}
}

func TestExtractTextImageStaysUnparsed(t *testing.T) {
	kind, text := ExtractText("shot.png", "image/png", []byte{0x89, 'P', 'N', 'G'})
	if kind != "image" || text != "" {
		t.Fatalf("image: kind=%q text=%q", kind, text)
	}
}

func TestExtractTextDocx(t *testing.T) {
	data := buildZip(t, map[string]string{
		"word/document.xml": `<?xml version="1.0"?><w:document><w:body>
<w:p><w:r><w:t>主机清单：</w:t></w:r><w:r><w:t>master01</w:t></w:r></w:p>
<w:p><w:r><w:t>worker01 &amp; worker02</w:t></w:r></w:p></w:body></w:document>`,
	})
	kind, text := ExtractText("inventory.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", data)
	if kind != "docx" {
		t.Fatalf("kind=%q", kind)
	}
	if !strings.Contains(text, "主机清单：master01") || !strings.Contains(text, "worker01 & worker02") {
		t.Fatalf("docx text=%q", text)
	}
}

func TestExtractTextXlsx(t *testing.T) {
	data := buildZip(t, map[string]string{
		"xl/sharedStrings.xml": `<sst><si><t>主机</t></si><si><t>IP</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData>
<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>
<row r="2"><c r="A2"><v>42</v></c><c r="B2" t="inlineStr"><is><t>10.0.0.9</t></is></c></row>
</sheetData></worksheet>`,
	})
	kind, text := ExtractText("hosts.xlsx", "", data)
	if kind != "xlsx" {
		t.Fatalf("kind=%q", kind)
	}
	for _, want := range []string{"A1=主机", "B1=IP", "A2=42", "B2=10.0.0.9"} {
		if !strings.Contains(text, want) {
			t.Fatalf("xlsx missing %q in %q", want, text)
		}
	}
}

func TestExtractTextPptx(t *testing.T) {
	data := buildZip(t, map[string]string{
		"ppt/slides/slide1.xml": `<p:sld><a:t>第一页标题</a:t><a:t>正文要点</a:t></p:sld>`,
		"ppt/slides/slide2.xml": `<p:sld><a:t>第二页</a:t></p:sld>`,
	})
	kind, text := ExtractText("deck.pptx", "", data)
	if kind != "pptx" || !strings.Contains(text, "[slide 1]") {
		t.Fatalf("kind=%q text=%q", kind, text)
	}
	if !strings.Contains(text, "第一页标题") || !strings.Contains(text, "第二页") {
		t.Fatalf("pptx text=%q", text)
	}
}

func TestExtractTextArchiveListing(t *testing.T) {
	data := buildZip(t, map[string]string{"a/b.txt": "x", "c.log": "yy"})
	kind, text := ExtractText("logs.zip", "application/zip", data)
	if kind != "archive" || !strings.Contains(text, "a/b.txt") || !strings.Contains(text, "c.log") {
		t.Fatalf("archive: kind=%q text=%q", kind, text)
	}
}

func TestExtractTextPDFLiteral(t *testing.T) {
	pdf := "%PDF-1.4\n4 0 obj\n<< /Length 44 >>\nstream\nBT /F1 12 Tf (Hello PDF) Tj ET\nendstream\nendobj\n%%EOF"
	kind, text := ExtractText("note.pdf", "application/pdf", []byte(pdf))
	if kind != "pdf" {
		t.Fatalf("kind=%q", kind)
	}
	if !strings.Contains(text, "Hello PDF") {
		t.Fatalf("pdf text=%q", text)
	}
}

func TestExtractTextPDFToUnicode(t *testing.T) {
	pdf := "%PDF-1.4\n1 0 obj\nstream\n/CMapName /Adobe-Identity-UCS def\n1 beginbfchar\n<0001> <4E2D>\n<0002> <6587>\nendbfchar\nendstream\nendobj\n" +
		"2 0 obj\nstream\nBT <00010002> Tj ET\nendstream\nendobj\n%%EOF"
	kind, text := ExtractText("cn.pdf", "application/pdf", []byte(pdf))
	if kind != "pdf" {
		t.Fatalf("kind=%q", kind)
	}
	if !strings.Contains(text, "中文") {
		t.Fatalf("pdf cmap text=%q", text)
	}
}

func TestExtractTextUnparseablePDFKeepsKind(t *testing.T) {
	kind, text := ExtractText("scan.pdf", "application/pdf", []byte("%PDF-1.4\n%%EOF"))
	if kind != "pdf" {
		t.Fatalf("kind=%q", kind)
	}
	if text != "" {
		t.Fatalf("expected empty text, got %q", text)
	}
}
