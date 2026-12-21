package attachment

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

// PDF 文本提取：PDF 没有"正文"概念，只能解压内容流后按文本操作符还原。
//
// 覆盖大多数由 Office/浏览器/LaTeX 导出的 PDF：
//   - FlateDecode 内容流（最常见）
//   - Tj / TJ / ' / " 的文本对象，字面串与十六进制串
//   - ToUnicode CMap（bfchar/bfrange）→ 中文等 CID 字体可还原
// 不覆盖：加密 PDF、扫描件（图片）、对象流内的跨流字体程序（提取不到就返回空）。
// 提取失败不是错误：kind 仍是 pdf，前端提示"未能提取正文"，避免谎称已解析。

const (
	maxPDFStreams = 400
	// maxPDFDecodedBytes 单份 PDF 所有内容流累计解压上限（16MiB）：
	// 单流 8MiB 上限 × 400 流理论可达 3.2GiB，会打爆内存。
	maxPDFDecodedBytes int64 = 16 << 20
)

func pdfText(data []byte) string {
	return pdfTextWithLimit(data, maxPDFDecodedBytes)
}

func pdfTextWithLimit(data []byte, maxDecoded int64) string {
	streams := pdfStreamsWithLimit(data, maxDecoded)
	if len(streams) == 0 {
		return ""
	}
	cmap := map[uint32]string{}
	for _, s := range streams {
		if bytes.Contains(s, []byte("beginbfchar")) || bytes.Contains(s, []byte("beginbfrange")) {
			parseToUnicode(s, cmap)
		}
	}
	var out strings.Builder
	for _, s := range streams {
		out.WriteString(contentText(s, cmap))
		out.WriteString("\n")
	}
	return collapseBlank(out.String())
}

// pdfStreams 找出所有可解码的内容流。
func pdfStreams(data []byte) [][]byte {
	return pdfStreamsWithLimit(data, maxPDFDecodedBytes)
}

func pdfStreamsWithLimit(data []byte, maxDecoded int64) [][]byte {
	var out [][]byte
	var total int64
	rest := data
	for len(out) < maxPDFStreams {
		i := bytes.Index(rest, []byte("stream"))
		if i < 0 {
			break
		}
		rest = rest[i+len("stream"):]
		// 去掉紧随其后的 CR/LF。
		for len(rest) > 0 && (rest[0] == '\r' || rest[0] == '\n') {
			rest = rest[1:]
		}
		j := bytes.Index(rest, []byte("endstream"))
		if j < 0 {
			break
		}
		raw := rest[:j]
		rest = rest[j+len("endstream"):]
		if len(raw) == 0 || len(raw) > 4<<20 {
			continue
		}
		if maxDecoded > 0 && total >= maxDecoded {
			break
		}
		limit := int64(8 << 20)
		if maxDecoded > 0 {
			if rem := maxDecoded - total; rem < limit {
				limit = rem
			}
			if limit <= 0 {
				break
			}
		}
		if decoded := inflateLimited(raw, limit); len(decoded) > 0 {
			total += int64(len(decoded))
			out = append(out, decoded)
			continue
		}
		// 未压缩文本流（少数生成器会这样写）。
		if bytes.Contains(raw, []byte("Tj")) || bytes.Contains(raw, []byte("TJ")) ||
			bytes.Contains(raw, []byte("beginbfchar")) || bytes.Contains(raw, []byte("beginbfrange")) {
			if maxDecoded > 0 && int64(len(raw)) > maxDecoded-total {
				continue
			}
			total += int64(len(raw))
			out = append(out, raw)
		}
	}
	return out
}

func inflate(raw []byte) []byte {
	return inflateLimited(raw, 8<<20)
}

func inflateLimited(raw []byte, limit int64) []byte {
	if limit <= 0 {
		return nil
	}
	if zr, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
		defer zr.Close()
		buf := new(bytes.Buffer)
		if _, err := buf.ReadFrom(io.LimitReader(zr, limit+1)); err == nil && buf.Len() > 0 {
			if int64(buf.Len()) > limit {
				return buf.Bytes()[:limit]
			}
			return buf.Bytes()
		}
	}
	fr := flate.NewReader(bytes.NewReader(raw))
	defer fr.Close()
	buf := new(bytes.Buffer)
	if _, err := buf.ReadFrom(io.LimitReader(fr, limit+1)); err == nil && buf.Len() > 0 {
		if int64(buf.Len()) > limit {
			return buf.Bytes()[:limit]
		}
		return buf.Bytes()
	}
	return nil
}

var (
	reBfchar  = regexp.MustCompile("(?s)beginbfchar(.*?)endbfchar")
	reBfrange = regexp.MustCompile("(?s)beginbfrange(.*?)endbfrange")
	rePair    = regexp.MustCompile("<([0-9A-Fa-f]+)>\\s*<([0-9A-Fa-f]+)>")
	reRange   = regexp.MustCompile("<([0-9A-Fa-f]+)>\\s*<([0-9A-Fa-f]+)>\\s*<([0-9A-Fa-f]+)>")
)

func parseToUnicode(stream []byte, cmap map[uint32]string) {
	text := string(stream)
	for _, block := range reBfchar.FindAllStringSubmatch(text, -1) {
		for _, m := range rePair.FindAllStringSubmatch(block[1], -1) {
			src, err1 := strconv.ParseUint(m[1], 16, 32)
			if err1 != nil {
				continue
			}
			cmap[uint32(src)] = utf16HexToString(m[2])
		}
	}
	for _, block := range reBfrange.FindAllStringSubmatch(text, -1) {
		for _, m := range reRange.FindAllStringSubmatch(block[1], -1) {
			lo, err1 := strconv.ParseUint(m[1], 16, 32)
			hi, err2 := strconv.ParseUint(m[2], 16, 32)
			start, err3 := strconv.ParseUint(m[3], 16, 32)
			if err1 != nil || err2 != nil || err3 != nil || hi < lo || hi-lo > 65535 {
				continue
			}
			for code := lo; code <= hi; code++ {
				cmap[uint32(code)] = string(rune(start + (code - lo)))
			}
		}
	}
}

// contentText 扫描一段内容流，按文本操作符还原文字。
func contentText(s []byte, cmap map[uint32]string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		switch s[i] {
		case '(':
			text, next := literalString(s, i)
			b.WriteString(decodeTextString([]byte(text), cmap))
			i = next
		case '<':
			if i+1 < len(s) && s[i+1] == '<' {
				i += 2 // 字典开始，跳过
				continue
			}
			hexStr, next := hexString(s, i)
			if len(hexStr) > 0 {
				b.WriteString(decodeTextString(hexStr, cmap))
			}
			i = next
		default:
			// 换行操作符：Td / TD / T* / ET 都表示新的一段。
			switch {
			case bytes.HasPrefix(s[i:], []byte("T*")):
				b.WriteString("\n")
				i += 2
			case bytes.HasPrefix(s[i:], []byte("Td")), bytes.HasPrefix(s[i:], []byte("TD")), bytes.HasPrefix(s[i:], []byte("ET")):
				b.WriteString("\n")
				i += 2
			default:
				i++
			}
		}
	}
	return b.String()
}

func literalString(s []byte, i int) (string, int) {
	// s[i] == '('
	i++
	var b strings.Builder
	depth := 1
	for i < len(s) {
		c := s[i]
		switch c {
		case '\\':
			if i+1 >= len(s) {
				return b.String(), i + 1
			}
			n := s[i+1]
			switch n {
			case 'n':
				b.WriteByte('\n')
				i += 2
			case 'r':
				b.WriteByte('\r')
				i += 2
			case 't':
				b.WriteByte('\t')
				i += 2
			case 'b', 'f':
				i += 2
			case '(', ')', '\\':
				b.WriteByte(n)
				i += 2
			default:
				if n >= '0' && n <= '7' {
					val := 0
					k := 0
					for k < 3 && i+1+k < len(s) && s[i+1+k] >= '0' && s[i+1+k] <= '7' {
						val = val*8 + int(s[i+1+k]-'0')
						k++
					}
					b.WriteByte(byte(val))
					i += 1 + k
				} else {
					i += 2
				}
			}
		case '(':
			depth++
			b.WriteByte(c)
			i++
		case ')':
			depth--
			if depth == 0 {
				return b.String(), i + 1
			}
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), i
}

func hexString(s []byte, i int) ([]byte, int) {
	// s[i] == '<'
	i++
	var hex []byte
	for i < len(s) && s[i] != '>' {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			hex = append(hex, c)
		}
		i++
	}
	if i < len(s) {
		i++
	}
	if len(hex)%2 == 1 {
		hex = append(hex, '0')
	}
	out := make([]byte, 0, len(hex)/2)
	for k := 0; k+1 < len(hex); k += 2 {
		v, err := strconv.ParseUint(string(hex[k:k+2]), 16, 8)
		if err != nil {
			continue
		}
		out = append(out, byte(v))
	}
	return out, i
}

// decodeTextString 优先按 CMap 解码（CID 字体），否则按 UTF-16BE/单字节处理。
func decodeTextString(raw []byte, cmap map[uint32]string) string {
	if len(raw) == 0 {
		return ""
	}
	if len(cmap) > 0 {
		var b strings.Builder
		matched := false
		for k := 0; k+1 < len(raw); k += 2 {
			code := uint32(raw[k])<<8 | uint32(raw[k+1])
			if v, ok := cmap[code]; ok {
				b.WriteString(v)
				matched = true
			} else {
				b.WriteString("?")
			}
		}
		if matched {
			return b.String()
		}
	}
	// 无 CMap：双字节 UTF-16BE 可解读，否则按 Latin-1。
	if len(raw)%2 == 0 {
		codes := make([]uint16, 0, len(raw)/2)
		ok := false
		for k := 0; k+1 < len(raw); k += 2 {
			c := uint16(raw[k])<<8 | uint16(raw[k+1])
			if c >= 0x20 && c != 0xFFFD {
				ok = true
			}
			codes = append(codes, c)
		}
		if ok {
			return string(utf16.Decode(codes))
		}
	}
	var b strings.Builder
	for _, c := range raw {
		if c >= 0x20 || c == '\n' || c == '\t' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func utf16HexToString(hexStr string) string {
	raw := make([]byte, 0, len(hexStr)/2)
	for k := 0; k+1 < len(hexStr); k += 2 {
		v, err := strconv.ParseUint(hexStr[k:k+2], 16, 8)
		if err != nil {
			return ""
		}
		raw = append(raw, byte(v))
	}
	codes := make([]uint16, 0, len(raw)/2)
	for k := 0; k+1 < len(raw); k += 2 {
		codes = append(codes, uint16(raw[k])<<8|uint16(raw[k+1]))
	}
	return string(utf16.Decode(codes))
}
