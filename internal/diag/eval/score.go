package eval

// score.go 评分口径（单源；测试锚定）：
// 根因命中（exact/别名/互含 + 否定/存疑语义判定，三态）+ 相似度
//（字符 bigram Dice）+ 证据覆盖（precision/recall/F1）→ 单用例通过判定。

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RootCauseHitRuleVersion 根因命中评分规则版本（#19、#20）。
// v1 = 归一化后纯双向子串互含：否定结论（"已排除 OOM"）与单字符短串
// （"o"）都被误判命中；v2 = 词长下限 + 否定/存疑语义窗 + 三态判定；
// v3 = 语义区间继承（#20 试点负样本暴露）：存疑/否定长候选（如整句
// 期望根因）的覆盖区间内出现的短别名（别名常是长根因句的子串）继承
// 同一语义，不再因超出词窗被误判命中。
// v4 = 识别紧邻或跨越候选起点的“未触发”，分别判定同一候选的多次提及。
// 报告产物携带本版本，规则升级时分数口径可追溯。
const RootCauseHitRuleVersion = "root-cause-hit/v4"

// RootCauseStatus 根因判定三态（#19 验收 2）：待复核不计入命中。
type RootCauseStatus int

const (
	// RootCauseMiss 明确未命中：无候选出现，或候选只出现在否定语义中。
	RootCauseMiss RootCauseStatus = iota
	// RootCauseReview 信息不足待复核：候选出现但被存疑/列举措辞包裹
	//（"可能是 OOM 或磁盘写满"）——保留待复核原因，不计入命中。
	RootCauseReview
	// RootCauseHit 明确命中。
	RootCauseHit
)

// RootCauseVerdict 单条根因判定结果：状态 + 人可读判断依据
// （#19 验收 3：报告逐用例输出判断依据）。
type RootCauseVerdict struct {
	Status RootCauseStatus
	Reason string
}

// 否定/存疑线索（归一化形态，即只含字母数字与 CJK）。
// 中文覆盖常见书面/口语否定与存疑措辞；英文覆盖结论常用句式。
// 匹配语义：线索出现在候选提及点的紧邻前窗（negationWindow）内才生效，
// 避免全文出现"排除"字样误伤无关候选。
var (
	negationCues = []string{
		"排除", "不是", "并非", "而不是", "而非", "没有", "未发生", "未出现",
		"不存在", "不符合", "不支持", "无异常", "无迹象", "已解",
		// 英文线索刻意不收 "no"：归一化后作为子串会命中 know/now/notable
		// 等无关词；否定语义由 not/without/ruledout/... 覆盖。
		"ruledout", "not", "without", "denied", "excluded", "negative",
	}
	hedgeCues = []string{
		"可能", "或许", "大概", "疑似", "怀疑", "猜测", "不确定", "待查", "待定",
		"或", "是否", "可疑",
		"possible", "possibly", "maybe", "suspected", "might", "couldbe",
		"unclear", "uncertain",
	}
	// negationWindow 是候选提及点之前参与线索判定的归一化 rune 窗口长度。
	// "已排除oom"（提到点前 3 字）、"并不是磁盘写满"（前 3 字）都能覆盖；
	// 不设全窗口防误伤（如"排除xx后怀疑yy"里 yy 的前窗是"怀疑"而非"排除"）。
	negationWindow = 8
	// negationSuffixWindow 是提及点之后的否定线索窗口（英文后置否定
	// "X has been ruled out"，短语较长，窗口取 24 个 rune）。
	negationSuffixWindow = 24
)

// normalizeRootCause 根因归一化：小写、去空白与标点（中英混排通用，
// 只保留字母数字与 CJK）。返回归一化串与 r原串字符的偏移映射中不需要
// 的部分——评分只用归一化串。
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

// isNegatedOrHedged 判定 candidate 在 actual 中某次出现是否落在否定/存疑
// 语义窗内。返回 (negated, hedged)。
// 全部按 rune 切窗（中文 1 字 = 3 字节，字节窗会截断线索导致漏判）；
// 前窗覆盖中文否定（"已排除 X"），后窗覆盖英文后置否定
// （"X has been ruled out"）。存疑线索只看前窗（后置的 "可能" 少见，
// 且 "X maybe Y" 语义多为主语另一候选）。
func isNegatedOrHedged(runes []rune, candidate string, runeIdx int) (bool, bool) {
	start := runeIdx - negationWindow
	if start < 0 {
		start = 0
	}
	prefix := string(runes[start:runeIdx])
	// “未触发 OOM”可以匹配“触发 OOM”或“OOM”。只在相邻位置判断，
	// 避免把“未触发告警，但已有 OOM 记录”误判为排除了 OOM。
	if strings.HasSuffix(prefix, "未触发") ||
		(strings.HasSuffix(prefix, "未") && strings.HasPrefix(candidate, "触发")) {
		return true, false
	}
	for _, cue := range negationCues {
		if strings.Contains(prefix, cue) {
			return true, false
		}
	}
	for _, cue := range hedgeCues {
		if strings.Contains(prefix, cue) {
			return false, true
		}
	}
	suffix := runes[runeIdx:]
	if len(suffix) > negationSuffixWindow {
		suffix = suffix[:negationSuffixWindow]
	}
	suffixStr := string(suffix)
	for _, cue := range negationCues {
		if strings.Contains(suffixStr, cue) {
			return true, false
		}
	}
	return false, false
}

// JudgeRootCause 根因命中三态判定（v4）：
//
//  1. 归一化后与达到最小长度的期望或任一别名完全一致 → Hit；
//  2. 互含（任一方向）需两侧归一化长度 ≥ minContainRunes——单字符
//     （"o"）这类无区分度短串不得靠互含命中（"坏道" 等有区分度短别名
//     保留）；候选出现点紧邻前窗命中否定线索 → 该候选被显式排除；
//     命中存疑线索 → 该候选为列举/不确定措辞，归入待复核；
//     此外，候选出现点落在已判定为否定/存疑的长候选覆盖区间内时，
//     继承同一语义（v3）——别名常是长根因句的子串，如「疑似<整句
//     根因>」里深处的别名距存疑线索超出词窗，不继承即被误判命中；
//  3. 任一候选以非否定方式出现 → Hit；全部候选仅被否定 → Miss
//     （模型明确排除了期望根因）；全部候选仅存疑出现 → Review。
//
// 空 actual 永不命中。
func JudgeRootCause(actual, expected string, aliases []string) RootCauseVerdict {
	a := normalizeRootCause(actual)
	if a == "" {
		return RootCauseVerdict{Status: RootCauseMiss, Reason: "结论根因为空"}
	}
	aRunes := []rune(a)
	cands := append([]string{expected}, aliases...)
	// v3 的区间继承要求「长候选先判」：覆盖区间只会来自循环中已处理的候选，
	// 短别名若先于它所在的长别名被判定，则无区间可继承，距存疑/否定线索又
	// 超出前窗时会被误判命中——判定结果不能依赖别名的声明顺序。按归一化
	// 长度降序处理；精确匹配是「任一候选相等即命中」，不受遍历次序影响。
	sort.SliceStable(cands, func(i, j int) bool {
		return len([]rune(normalizeRootCause(cands[i]))) > len([]rune(normalizeRootCause(cands[j])))
	})
	sawNegated, sawHedged := false, false
	// 已判定候选的覆盖区间（rune 坐标，v3 语义区间继承）。
	var negRegions, hedgeRegions [][2]int
	inRegion := func(idx, end int, regions [][2]int) bool {
		for _, r := range regions {
			if idx >= r[0] && end <= r[1] {
				return true
			}
		}
		return false
	}
	for _, cand := range cands {
		c := normalizeRootCause(cand)
		if c == "" {
			continue
		}
		// 命中（精确或互含）都要求候选本身有区分度（≥ minContainRunes）：
		// 挡 "o"=="o" 的平凡精确与 "o" ⊂ "oomkill" 的平凡互含；
		// "坏道"/"丢包" 等有区分度短别名不受影响。
		cRunes := []rune(c)
		if len(cRunes) < minContainRunes {
			continue
		}
		if a == c {
			return RootCauseVerdict{Status: RootCauseHit, Reason: "精确匹配（归一化）"}
		}
		// 同一候选可能在前窗被否定、在后窗被确认。分别检查所有提及，
		// 只从此前处理过的长候选继承语义。
		longNeg, longHedge := negRegions, hedgeRegions
		rest, offset := a, 0
		for {
			before, after, found := strings.Cut(rest, c)
			if !found {
				break
			}
			runeIdx := offset + utf8.RuneCountInString(before)
			end := runeIdx + len(cRunes)
			rest, offset = after, end
			negated, hedged := isNegatedOrHedged(aRunes, c, runeIdx)
			switch {
			case negated || inRegion(runeIdx, end, longNeg):
				sawNegated = true
				negRegions = append(negRegions, [2]int{runeIdx, end})
			case hedged || inRegion(runeIdx, end, longHedge):
				sawHedged = true
				hedgeRegions = append(hedgeRegions, [2]int{runeIdx, end})
			default:
				return RootCauseVerdict{Status: RootCauseHit, Reason: "互含命中（候选出现于结论）"}
			}
		}
		if offset == 0 && strings.Contains(c, a) {
			// actual 更短（"坏道" ⊂ 期望长句）：actual 自身即完整结论且
			// 长度 ≥ minContainRunes 才有区分度；无措辞窗可言，直接视为出现。
			if len(aRunes) >= minContainRunes {
				return RootCauseVerdict{Status: RootCauseHit, Reason: "互含命中（结论为候选子串）"}
			}
		}
	}
	switch {
	case sawHedged:
		return RootCauseVerdict{Status: RootCauseReview, Reason: "候选仅以存疑/列举措辞出现，未下结论（待复核，不计入命中）"}
	case sawNegated:
		return RootCauseVerdict{Status: RootCauseMiss, Reason: "候选仅出现在否定语义中（期望根因被结论显式排除）"}
	default:
		return RootCauseVerdict{Status: RootCauseMiss, Reason: "期望根因及其别名均未出现"}
	}
}

// minContainRunes 是互含命中对被包含侧（needle）归一化长度的下限（rune 数）。
// 2 = 中文最短有区分度别名（"坏道"/"丢包"）仍可互含，单字符（"o"）不行。
const minContainRunes = 2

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
