package eval

// score.go 评分口径（单源；测试锚定）：
// 根因命中（exact/别名/互含）+ 相似度（字符 bigram Dice）+ 证据覆盖
//（precision/recall/F1）→ 单用例通过判定。

import (
	"strings"
	"unicode"
)

// normalizeRootCause 根因归一化：小写、去空白与标点（中英混排通用，
// 只保留字母数字与 CJK）。
func normalizeRootCause(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// RootCauseHit 根因命中判定：
//  1. 归一化后与期望或任一别名完全一致；
//  2. 或归一化后互为包含（"oom kill" ⊃ "oom" 这类措辞粒度差）。
//
// 空 actual 永不命中。
func RootCauseHit(actual, expected string, aliases []string) bool {
	a := normalizeRootCause(actual)
	if a == "" {
		return false
	}
	for _, cand := range append([]string{expected}, aliases...) {
		c := normalizeRootCause(cand)
		if c == "" {
			continue
		}
		if a == c || strings.Contains(a, c) || strings.Contains(c, a) {
			return true
		}
	}
	return false
}

// RootCauseSimilarity 字符 bigram Sørensen–Dice 相似度（0~1）。
// 中英混排均可（按 rune 切 bigram）；任一侧不足 2 个字符时退化为
// 归一化相等 → 1，否则 0。
func RootCauseSimilarity(actual, expected string) float64 {
	a, b := normalizeRootCause(actual), normalizeRootCause(expected)
	if a == "" || b == "" {
		return 0
	}
	bigrams := func(s string) map[string]int {
		r := []rune(s)
		out := map[string]int{}
		if len(r) < 2 {
			out[s] = 1
			return out
		}
		for i := 0; i+1 < len(r); i++ {
			out[string(r[i:i+2])]++
		}
		return out
	}
	ba, bb := bigrams(a), bigrams(b)
	if len(ba) == 1 && len(bb) == 1 {
		if a == b {
			return 1
		}
		return 0
	}
	common := 0
	for g, n := range ba {
		if m, ok := bb[g]; ok {
			// 多重集交集取 min。
			if m < n {
				n = m
			}
			common += n
		}
	}
	// Dice = 2|A∩B| / (|A|+|B|)，多重集口径。
	totalA, totalB := 0, 0
	for _, n := range ba {
		totalA += n
	}
	for _, n := range bb {
		totalB += n
	}
	if totalA+totalB == 0 {
		return 0
	}
	return 2 * float64(common) / float64(totalA+totalB)
}

// EvidenceScore 证据覆盖评分（集合口径，去重后计算）。
type EvidenceScore struct {
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	F1        float64 `json:"f1"`
}

// ScoreEvidence 结论引用集 vs 期望集：precision=引用中命中的比例，
// recall=期望被引用的比例；任一侧为空按 0（期望集非空由 schema 保证）。
func ScoreEvidence(cited, expected []string) EvidenceScore {
	citedSet := toSet(cited)
	expSet := toSet(expected)
	if len(expSet) == 0 {
		return EvidenceScore{}
	}
	hit := 0
	for id := range expSet {
		if citedSet[id] {
			hit++
		}
	}
	prec := 0.0
	if len(citedSet) > 0 {
		prec = float64(hit) / float64(len(citedSet))
	}
	rec := float64(hit) / float64(len(expSet))
	f1 := 0.0
	if prec+rec > 0 {
		f1 = 2 * prec * rec / (prec + rec)
	}
	return EvidenceScore{Precision: prec, Recall: rec, F1: f1}
}

func toSet(ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" {
			out[id] = true
		}
	}
	return out
}
