package attachment

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"
)

// Office Open XML 三件套本质是 zip + xml：只取正文文本节点，
// 保留段落/工作表/幻灯片的结构边界，不解析样式与二进制对象。

const maxZipEntryBytes = 8 << 20

func openZip(data []byte) (*zip.Reader, error) {
	return zip.NewReader(bytes.NewReader(data), int64(len(data)))
}

// readZipEntry 读取单个条目；不存在或超大返回 nil。
func readZipEntry(zr *zip.Reader, name string) []byte {
	for _, f := range zr.File {
		if !strings.EqualFold(f.Name, name) {
			continue
		}
		if f.UncompressedSize64 > uint64(maxZipEntryBytes) {
			return nil
		}
		rc, err := f.Open()
		if err != nil {
			return nil
		}
		defer rc.Close()
		buf := new(bytes.Buffer)
		if _, err := buf.ReadFrom(io.LimitReader(rc, maxZipEntryBytes)); err != nil {
			return nil
		}
		return buf.Bytes()
	}
	return nil
}

// zipNames 返回按名称过滤的条目名（排序后），供 pptx 逐页读取。
func zipNames(zr *zip.Reader, prefix, suffix string) []string {
	var out []string
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, prefix) && strings.HasSuffix(f.Name, suffix) {
			out = append(out, f.Name)
		}
	}
	sort.Strings(out)
	return out
}

// docxText 提取 word/document.xml 的文本，段落换行。
func docxText(data []byte) string {
	zr, err := openZip(data)
	if err != nil {
		return ""
	}
	xmlBody := readZipEntry(zr, "word/document.xml")
	if len(xmlBody) == 0 {
		return ""
	}
	s := string(xmlBody)
	// 段落/换行/制表先转成占位分隔，避免 <w:t> 抽取时丢失结构。
	s = strings.ReplaceAll(s, "</w:p>", "\n")
	s = strings.ReplaceAll(s, "<w:br/>", "\n")
	s = strings.ReplaceAll(s, "<w:tab/>", "\t")
	var b strings.Builder
	for _, seg := range strings.Split(s, "<w:t") {
		start := strings.Index(seg, ">")
		if start < 0 {
			continue
		}
		end := strings.Index(seg[start:], "</w:t>")
		if end < 0 {
			continue
		}
		b.WriteString(xmlUnescape(seg[start+1 : start+end]))
	}
	out := b.String()
	if strings.TrimSpace(out) == "" {
		return ""
	}
	return collapseBlank(out)
}

// xlsxText 读共享字符串 + 每张工作表，按行输出（tab 分隔单元格）。
func xlsxText(data []byte) string {
	zr, err := openZip(data)
	if err != nil {
		return ""
	}
	shared := []string{}
	if body := readZipEntry(zr, "xl/sharedStrings.xml"); len(body) > 0 {
		for _, si := range betweenAll(string(body), "<si>", "</si>") {
			var b strings.Builder
			for _, t := range betweenAll(si, "<t", "</t>") {
				// 去掉 <t ...> 属性。
				if i := strings.Index(t, ">"); i >= 0 {
					t = t[i+1:]
				}
				b.WriteString(xmlUnescape(t))
			}
			shared = append(shared, b.String())
		}
	}
	sheets := zipNames(zr, "xl/worksheets/", ".xml")
	if len(sheets) == 0 {
		return ""
	}
	var out strings.Builder
	for i, name := range sheets {
		body := readZipEntry(zr, name)
		if len(body) == 0 {
			continue
		}
		out.WriteString(fmt.Sprintf("[sheet %d]\n", i+1))
		for _, row := range betweenAll(string(body), "<row", "</row>") {
			var cells []string
			for _, c := range betweenAll(row, "<c", "</c>") {
				ref := attr(c, "r")
				typ := attr(c, "t")
				val := ""
				if strings.Contains(typ, "inlineStr") {
					for _, t := range betweenAll(c, "<t", "</t>") {
						if i := strings.Index(t, ">"); i >= 0 {
							t = t[i+1:]
						}
						val += xmlUnescape(t)
					}
				} else if v := betweenFirst(c, "<v", "</v>"); v != "" {
					if i := strings.Index(v, ">"); i >= 0 {
						v = v[i+1:]
					}
					v = xmlUnescape(strings.TrimSpace(v))
					if strings.Contains(typ, "s") {
						if idx, err := atoiSafe(v); err == nil && idx >= 0 && idx < len(shared) {
							v = shared[idx]
						}
					}
					val = v
				}
				if val == "" {
					continue
				}
				if ref != "" {
					cells = append(cells, ref+"="+val)
				} else {
					cells = append(cells, val)
				}
			}
			if len(cells) > 0 {
				out.WriteString(strings.Join(cells, "\t"))
				out.WriteString("\n")
			}
		}
		out.WriteString("\n")
	}
	return collapseBlank(out.String())
}

// pptxText 逐页提取 <a:t> 文本。
func pptxText(data []byte) string {
	zr, err := openZip(data)
	if err != nil {
		return ""
	}
	slides := zipNames(zr, "ppt/slides/slide", ".xml")
	if len(slides) == 0 {
		return ""
	}
	var out strings.Builder
	for i, name := range slides {
		body := readZipEntry(zr, name)
		if len(body) == 0 {
			continue
		}
		out.WriteString(fmt.Sprintf("[slide %d]\n", i+1))
		for _, t := range betweenAll(string(body), "<a:t", "</a:t>") {
			if j := strings.Index(t, ">"); j >= 0 {
				t = t[j+1:]
			}
			if text := strings.TrimSpace(xmlUnescape(t)); text != "" {
				out.WriteString(text)
				out.WriteString("\n")
			}
		}
		out.WriteString("\n")
	}
	return collapseBlank(out.String())
}

// zipListing 列出归档条目（名称 + 大小），不递归解包，避免 zip 炸弹。
func zipListing(data []byte) string {
	zr, err := openZip(data)
	if err != nil {
		return ""
	}
	var out strings.Builder
	out.WriteString(fmt.Sprintf("archive entries: %d\n", len(zr.File)))
	limit := len(zr.File)
	if limit > 300 {
		limit = 300
	}
	for i := 0; i < limit; i++ {
		f := zr.File[i]
		out.WriteString(fmt.Sprintf("%-60s %10d\n", f.Name, f.UncompressedSize64))
	}
	if limit < len(zr.File) {
		out.WriteString(fmt.Sprintf("... (%d more entries)\n", len(zr.File)-limit))
	}
	return out.String()
}

// ---------- 小工具 ----------

func betweenAll(s, open, close string) []string {
	var out []string
	for {
		i := strings.Index(s, open)
		if i < 0 {
			return out
		}
		s = s[i+len(open):]
		j := strings.Index(s, close)
		if j < 0 {
			return out
		}
		out = append(out, s[:j])
		s = s[j+len(close):]
	}
}

func betweenFirst(s, open, close string) string {
	i := strings.Index(s, open)
	if i < 0 {
		return ""
	}
	s = s[i+len(open):]
	j := strings.Index(s, close)
	if j < 0 {
		return ""
	}
	return s[:j]
}

// attr 取标签属性值，如 <c r="A1" t="s">
func attr(tag, name string) string {
	key := " " + name + "=\""
	i := strings.Index(tag, key)
	if i < 0 {
		return ""
	}
	rest := tag[i+len(key):]
	if j := strings.Index(rest, "\""); j >= 0 {
		return rest[:j]
	}
	return ""
}

func atoiSafe(s string) (int, error) {
	n := 0
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not a number")
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}

func xmlUnescape(s string) string {
	r := strings.NewReplacer(
		"&lt;", "<", "&gt;", ">", "&quot;", "\"", "&apos;", "'",
		"&#10;", "\n", "&#9;", "\t", "&amp;", "&",
	)
	return r.Replace(s)
}

func collapseBlank(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			blank++
			if blank > 1 {
				continue
			}
			out = append(out, "")
			continue
		}
		blank = 0
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func clipText(s string) string {
	if len(s) <= MaxTextBytes {
		return s
	}
	cut := MaxTextBytes
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut] + "\n...[truncated]"
}
