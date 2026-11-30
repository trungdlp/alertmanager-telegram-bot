package alertmanager

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Matcher is an API v2 label matcher.
type Matcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual *bool  `json:"isEqual,omitempty"`
}

// Equal reports whether the matcher is an equality (= or =~) matcher.
func (m Matcher) Equal() bool { return m.IsEqual == nil || *m.IsEqual }

// Op returns the operator string.
func (m Matcher) Op() string {
	switch {
	case m.IsRegex && m.Equal():
		return "=~"
	case m.IsRegex:
		return "!~"
	case m.Equal():
		return "="
	default:
		return "!="
	}
}

// String renders the matcher as name="value".
func (m Matcher) String() string {
	return m.Name + m.Op() + strconv.Quote(m.Value)
}

// Matches reports whether the matcher matches the label value (missing labels are "").
func (m Matcher) Matches(labels KV) bool {
	v := labels[m.Name]
	var ok bool
	if m.IsRegex {
		re, err := regexp.Compile("^(?:" + m.Value + ")$")
		if err != nil {
			return false
		}
		ok = re.MatchString(v)
	} else {
		ok = v == m.Value
	}
	if !m.Equal() {
		return !ok
	}
	return ok
}

// MatchesEmpty reports whether the matcher matches a missing/empty label.
func (m Matcher) MatchesEmpty() bool { return m.Matches(KV{}) }

func boolPtr(b bool) *bool { return &b }

// NewEqual returns a name="value" matcher.
func NewEqual(name, value string) Matcher {
	return Matcher{Name: name, Value: value, IsEqual: boolPtr(true)}
}

// Matchers is a list of matchers combined with AND.
type Matchers []Matcher

// Matches reports whether all matchers match.
func (ms Matchers) Matches(labels KV) bool {
	for _, m := range ms {
		if !m.Matches(labels) {
			return false
		}
	}
	return true
}

// Sorted returns a copy sorted by name, operator and value.
func (ms Matchers) Sorted() Matchers {
	out := append(Matchers(nil), ms...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Op() != out[j].Op() {
			return out[i].Op() < out[j].Op()
		}
		return out[i].Value < out[j].Value
	})
	return out
}

// Key returns a canonical representation used for set comparison.
func (ms Matchers) Key() string {
	parts := make([]string, 0, len(ms))
	for _, m := range ms.Sorted() {
		parts = append(parts, m.String())
	}
	return strings.Join(parts, ",")
}

// SameSet reports whether two matcher lists are equal as sets.
func (ms Matchers) SameSet(o Matchers) bool { return ms.Key() == o.Key() }

// String renders {a="b", c=~"d"}.
func (ms Matchers) String() string {
	parts := make([]string, 0, len(ms))
	for _, m := range ms.Sorted() {
		parts = append(parts, m.String())
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// FromLabels returns equality matchers for every label in the set.
func FromLabels(labels KV) Matchers {
	out := make(Matchers, 0, len(labels))
	for _, p := range labels.SortedPairs() {
		out = append(out, NewEqual(p.Name, p.Value))
	}
	return out
}

var labelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// ParseMatcher parses a single matcher such as severity="critical", job=~"api.*" or env!=prod.
func ParseMatcher(s string) (Matcher, error) {
	s = strings.TrimSpace(s)
	idx := strings.IndexAny(s, "=!")
	if idx <= 0 {
		return Matcher{}, fmt.Errorf("invalid matcher %q: expected name=\"value\"", s)
	}
	name := strings.TrimSpace(s[:idx])
	rest := s[idx:]
	var op string
	for _, cand := range []string{"=~", "!~", "!=", "="} {
		if strings.HasPrefix(rest, cand) {
			op = cand
			break
		}
	}
	if op == "" {
		return Matcher{}, fmt.Errorf("invalid matcher %q: unknown operator", s)
	}
	if !labelNameRE.MatchString(name) {
		return Matcher{}, fmt.Errorf("invalid matcher %q: bad label name %q", s, name)
	}
	raw := strings.TrimSpace(rest[len(op):])
	val := raw
	if strings.HasPrefix(raw, `"`) {
		v, err := strconv.Unquote(raw)
		if err != nil {
			return Matcher{}, fmt.Errorf("invalid matcher %q: bad quoted value", s)
		}
		val = v
	} else if strings.ContainsFunc(raw, unicode.IsSpace) || strings.ContainsAny(raw, `",{}`) {
		return Matcher{}, fmt.Errorf("invalid matcher %q: quote values containing spaces or punctuation", s)
	}
	m := Matcher{Name: name, Value: val}
	switch op {
	case "=":
		m.IsEqual = boolPtr(true)
	case "!=":
		m.IsEqual = boolPtr(false)
	case "=~":
		m.IsRegex, m.IsEqual = true, boolPtr(true)
	case "!~":
		m.IsRegex, m.IsEqual = true, boolPtr(false)
	}
	if m.IsRegex {
		if _, err := regexp.Compile("^(?:" + val + ")$"); err != nil {
			return Matcher{}, fmt.Errorf("invalid matcher %q: %w", s, err)
		}
	}
	return m, nil
}

// ParseMatchers parses a list like `{a="b", c=~"d"}` or `a="b" c="d"` or `a="b",c="d"`.
func ParseMatchers(s string) (Matchers, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "{")
	s = strings.TrimSuffix(s, "}")
	var parts []string
	var cur strings.Builder
	inQuote, escaped := false, false
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			parts = append(parts, t)
		}
		cur.Reset()
	}
	for _, r := range s {
		switch {
		case escaped:
			escaped = false
		case r == '\\' && inQuote:
			escaped = true
		case r == '"':
			inQuote = !inQuote
		case !inQuote && (r == ',' || unicode.IsSpace(r)):
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	if inQuote {
		return nil, fmt.Errorf("unterminated quote in %q", s)
	}
	flush()
	// Re-join "name" "=" "value" fragments split by spaces around operators.
	var joined []string
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		for (strings.HasSuffix(p, "=") || strings.HasSuffix(p, "~") || isOpOnly(parts, i+1)) && i+1 < len(parts) {
			i++
			p += parts[i]
		}
		joined = append(joined, p)
	}
	out := make(Matchers, 0, len(joined))
	for _, p := range joined {
		m, err := ParseMatcher(p)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func isOpOnly(parts []string, i int) bool {
	if i >= len(parts) {
		return false
	}
	p := parts[i]
	return strings.HasPrefix(p, "=") || strings.HasPrefix(p, "!=") || strings.HasPrefix(p, "!~")
}
