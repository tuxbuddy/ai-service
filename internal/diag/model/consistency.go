package model

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// ObservationRuleVersion is independent of the lexical root cause score.
const ObservationRuleVersion = "observation/v2"

// Only reject explicit, checkable contradictions. These patterns cannot
// certify the rest of a diagnosis or infer causality from an exit status.
const (
	number    = `([+-]?[0-9]+(?:\.[0-9]+)?)`
	magnitude = number + `\s*(毫秒|微秒|纳秒|秒|ms|us|μs|µs|ns|s|%|％|[KMGT]i?B|B|cores?|核)`
	rising    = `升|上升|升高|增|增加|增长|提高|上涨|涨|攀升|增大|延长|rose|grew|increased|climbed`
	falling   = `降|下降|降低|减少|减小|下跌|跌|回落|缩短|fell|dropped|decreased|declined`
)

var (
	changeZH        = regexp.MustCompile(`(?i)(?:从|由)\s*` + magnitude + `\s*(` + rising + "|" + falling + `)(?:到|至|为)\s*` + magnitude)
	changeEN        = regexp.MustCompile(`(?i)\b(rose|grew|increased|climbed|fell|dropped|decreased|declined)\s+from\s+` + magnitude + `\s+to\s+` + magnitude)
	upwards         = regexp.MustCompile(`(?i)^(?:` + rising + `)$`)
	percentile      = regexp.MustCompile(`(?i)p[1-9][0-9](?:\.[0-9]+)?`)
	suffix          = regexp.MustCompile(`^[A-Za-z0-9_/·⁻]`)
	conditional     = regexp.MustCompile(`(?i)如果|若|假设|预期|预计|假如|目标是|\b(?:if|unless|would|could|might|hypothetical)\b`)
	negated         = regexp.MustCompile(`(?i)并非|并未|并没|不是|没有|未能|并不|不能|(?:未|不会|不应|没)\s*$|\b(?:not|never|didn't|hasn't)\b`)
	corrected       = regexp.MustCompile(`(?i)^[^。！？；;!?，,\n]{0,18}(?:有误|说法不对|错误的|不成立|不正确|is (?:false|wrong|incorrect))`)
	markup          = strings.NewReplacer("**", "", "\x60", "")
	exitDescription = regexp.MustCompile(`(?i)(?:退出(?:状态)?码|\bexit[ _-]*(?:code|status))\s*(?:[:：=为是]\s*)?([0-9]{1,3})\s*[（(]\s*(SIG[A-Z]+)\s*[)）]`)
)

// Only use signals whose numbers are shared by the supported Linux targets.
// A matching description is not evidence that a process was killed.
var linuxSignals = map[string]int{
	"SIGHUP": 1, "SIGINT": 2, "SIGQUIT": 3, "SIGILL": 4, "SIGTRAP": 5,
	"SIGABRT": 6, "SIGFPE": 8, "SIGKILL": 9, "SIGSEGV": 11, "SIGPIPE": 13,
	"SIGALRM": 14, "SIGTERM": 15,
}

func quantity(raw any) (float64, bool) {
	var s string
	switch v := raw.(type) {
	case string:
		s = strings.TrimSpace(v)
	case json.Number:
		s = v.String()
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case float32:
		return quantity(float64(v))
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		b, err := json.Marshal(v)
		if err != nil {
			return 0, false
		}
		s = string(b)
	default:
		return 0, false
	}
	x, err := strconv.ParseFloat(s, 64)
	return x, err == nil && !math.IsInf(x, 0) && !math.IsNaN(x)
}

func unitName(s string) string {
	switch s {
	case "毫秒", "milliseconds", "millisecond":
		return "ms"
	case "微秒", "µs", "μs", "microseconds":
		return "us"
	case "纳秒", "nanoseconds":
		return "ns"
	case "秒", "seconds":
		return "s"
	case "％", "percent":
		return "%"
	case "核", "core":
		return "cores"
	}
	return s
}

type point struct {
	value float64
	at    time.Time
}

type seriesKey struct {
	agent                                          uint64
	source, resource, metric, labels, unit, window string
}

type observations struct {
	series map[seriesKey][]point
	exits  map[int]bool
}

func citedObservations(rows []*evidence.Record, ids []string, usable map[string]bool) observations {
	cited := make(map[string]bool, len(ids))
	for _, id := range ids {
		cited[id] = true
	}
	obs := observations{series: make(map[seriesKey][]point), exits: make(map[int]bool)}
	for _, r := range rows {
		if r == nil || !cited[r.EvidenceID] || !usable[r.EvidenceID] {
			continue
		}
		val, ok := quantity(r.Value)
		if !ok {
			continue
		}
		kind := strings.ToLower(r.Kind)
		switch kind {
		case "process.exit_code", "container.exit_code", "container_exit_code", "exit_code":
			if val >= 0 && val <= 255 && math.Trunc(val) == val {
				obs.exits[int(val)] = true
			}
		}
		if percentileKey(kind) == "" {
			continue
		}
		var labels string
		if len(r.Labels) > 0 {
			raw, err := json.Marshal(r.Labels)
			if err != nil {
				continue
			}
			labels = string(raw)
		}
		k := seriesKey{r.AgentID, r.Source, r.ResourceID, kind, labels, unitName(r.Unit), r.Window}
		t, err := time.Parse(time.RFC3339Nano, r.ObservedAt)
		if err == nil {
			obs.series[k] = append(obs.series[k], point{val, t})
		}
	}
	return obs
}

func statedValue(s string) (value, precision float64, ok bool) {
	value, ok = quantity(s)
	_, fraction, _ := strings.Cut(s, ".")
	return value, 0.5 * math.Pow10(-len(fraction)), ok
}

func (obs observations) reversed(key, unit string, a, da, b, db float64) bool {
	// A single pair with two distinct times is needed. Don't break ties
	// using the order of references, or compare unrelated resources.
	matched := false
	for series, pair := range obs.series {
		if series.unit != unit || len(pair) != 2 || percentileKey(series.metric) != key {
			continue
		}
		first, last := pair[0], pair[1]
		if first.at.Equal(last.at) {
			continue
		}
		if first.at.After(last.at) {
			first, last = last, first
		}
		if math.Abs(first.value-a) <= da && math.Abs(last.value-b) <= db {
			return false
		}
		if math.Abs(last.value-a) <= da && math.Abs(first.value-b) <= db {
			matched = true
		}
	}
	return matched
}

// Match a complete percentile token, including metric names such as
// http.request.duration.p95 or duration_p95_ms. Never match app95 or P950.
func percentileKey(s string) string {
	asciiLetterOrDigit := func(b byte) bool { return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9') }
	m := percentile.FindStringIndex(s)
	if m == nil || m[0] > 0 && asciiLetterOrDigit(s[m[0]-1]) || m[1] < len(s) && asciiLetterOrDigit(s[m[1]]) || percentile.MatchString(s[m[1]:]) {
		return ""
	}
	return strings.ToLower(s[m[0]:m[1]])
}

// Only use a subject in the same clause as the comparison. Conditions can
// span clauses. A denial or an explicit correction is not an assertion.
func claimContext(text string, m []int) (string, bool) {
	prefix := text[max(0, m[0]-384):m[0]]
	if i := strings.LastIndexAny(prefix, "。！？；;!?\n"); i >= 0 {
		prefix = prefix[i:]
	}
	if i := strings.LastIndex(prefix, ". "); i >= 0 {
		prefix = prefix[i+2:]
	}
	if conditional.MatchString(prefix) || corrected.MatchString(text[m[1]:min(len(text), m[1]+96)]) {
		return "", false
	}
	if i := strings.LastIndexAny(prefix, ",，"); i >= 0 {
		prefix = prefix[i:]
	}
	return prefix, !negated.MatchString(prefix)
}

func (obs observations) conflict(text string) (string, string) {
	text = markup.Replace(text)
	for _, m := range exitDescription.FindAllStringSubmatchIndex(text, -1) {
		if _, ok := claimContext(text, m); !ok {
			continue
		}
		code, _ := strconv.Atoi(text[m[2]:m[3]])
		sig, known := linuxSignals[strings.ToUpper(text[m[4]:m[5]])]
		if known && obs.exits[code] && code > 128 && code != 128+sig {
			return "exit_signal", "退出码与标注的 Linux 信号不匹配"
		}
	}
	for _, pattern := range []*regexp.Regexp{changeZH, changeEN} {
		for _, m := range pattern.FindAllStringSubmatchIndex(text, -1) {
			get := func(i int) string { return text[m[2*i]:m[2*i+1]] }
			left, u, verb := get(1), get(2), get(3)
			if pattern == changeEN {
				verb, left, u = get(1), get(2), get(3)
			}
			prefix, asserted := claimContext(text, m)
			if !asserted || suffix.MatchString(text[m[1]:]) || unitName(u) != unitName(get(5)) {
				continue
			}
			a, da, ok1 := statedValue(left)
			b, db, ok2 := statedValue(get(4))
			if !ok1 || !ok2 || a == b {
				continue
			}
			if upwards.MatchString(verb) != (a < b) {
				return "trend_direction", "变化方向与所述同单位数值矛盾"
			}
			if key := percentileKey(prefix); key != "" && obs.reversed(key, unitName(u), a, da, b, db) {
				return "time_order", "所述先后顺序与引用观测的时间戳相反"
			}
		}
	}
	return "", ""
}
