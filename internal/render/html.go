package render

import (
	"strings"
	"unicode/utf8"
)

// MaxMessageLength is Telegram's limit for message text (UTF-16 code units).
const MaxMessageLength = 4096

// UTF16Len returns the length of s in UTF-16 code units, which is how Telegram counts.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

type token struct {
	text    string
	tag     string // tag name for tags
	closing bool
	isTag   bool
}

// nextToken returns the next HTML token (tag, entity or rune) at s.
func nextToken(s string) token {
	switch s[0] {
	case '<':
		if end := strings.IndexByte(s, '>'); end > 0 {
			raw := s[:end+1]
			inner := strings.TrimSpace(raw[1 : len(raw)-1])
			closing := strings.HasPrefix(inner, "/")
			inner = strings.TrimPrefix(inner, "/")
			name := inner
			if i := strings.IndexAny(name, " \t\n/"); i >= 0 {
				name = name[:i]
			}
			return token{text: raw, tag: strings.ToLower(name), closing: closing, isTag: true}
		}
	case '&':
		if end := strings.IndexByte(s, ';'); end > 0 && end <= 10 {
			return token{text: s[:end+1]}
		}
	}
	_, size := utf8.DecodeRuneInString(s)
	return token{text: s[:size]}
}

const ellipsis = "…"

// TruncateHTML shortens Telegram-HTML s to at most limit UTF-16 units, never cutting
// inside a tag or entity, and closes any tags left open. It appends "…" when cut.
func TruncateHTML(s string, limit int) string {
	if UTF16Len(s) <= limit {
		return s
	}
	var (
		b     strings.Builder
		stack []string
		used  int
	)
	closers := func() int {
		n := 0
		for _, t := range stack {
			n += len("</>") + len(t)
		}
		return n
	}
	rest := s
	for rest != "" {
		tk := nextToken(rest)
		l := UTF16Len(tk.text)
		extra := 0
		if tk.isTag && !tk.closing {
			extra = len("</>") + len(tk.tag)
		}
		if used+l+extra+closers()+1 > limit {
			break
		}
		b.WriteString(tk.text)
		used += l
		if tk.isTag {
			if tk.closing {
				for i := len(stack) - 1; i >= 0; i-- {
					if stack[i] == tk.tag {
						stack = append(stack[:i], stack[i+1:]...)
						break
					}
				}
			} else {
				stack = append(stack, tk.tag)
			}
		}
		rest = rest[len(tk.text):]
	}
	// Drop a dangling empty opening tag such as "<b>" right before the cut.
	out := b.String()
	b.Reset()
	b.WriteString(strings.TrimRight(out, " \n\t"))
	b.WriteString(ellipsis)
	for i := len(stack) - 1; i >= 0; i-- {
		b.WriteString("</" + stack[i] + ">")
	}
	return b.String()
}

// Split packs header, chunks and footer into messages of at most limit UTF-16
// units, splitting only between chunks. A chunk that is too large on its own is
// truncated. At most maxParts messages are produced; omitted chunks are counted
// and returned so the caller can mention them.
func Split(header string, chunks []string, footer string, limit, maxParts int) (parts []string, omitted int) {
	const sep = "\n\n"
	var cur strings.Builder
	curLen := 0
	appendPiece := func(p string) bool {
		pl := UTF16Len(p)
		if curLen > 0 && curLen+len(sep)+pl > limit {
			return false
		}
		if curLen > 0 {
			cur.WriteString(sep)
			curLen += len(sep)
		}
		cur.WriteString(p)
		curLen += pl
		return true
	}
	flush := func() {
		if curLen > 0 {
			parts = append(parts, cur.String())
			cur.Reset()
			curLen = 0
		}
	}
	add := func(p string) bool {
		if p == "" {
			return true
		}
		if UTF16Len(p) > limit {
			p = TruncateHTML(p, limit)
		}
		if appendPiece(p) {
			return true
		}
		if len(parts)+1 >= maxParts {
			return false
		}
		flush()
		appendPiece(p)
		return true
	}
	add(header)
	for i, c := range chunks {
		if !add(c) {
			omitted = len(chunks) - i
			break
		}
	}
	if footer != "" && !appendPiece(footer) && len(parts)+1 < maxParts {
		flush()
		appendPiece(footer)
	}
	flush()
	return parts, omitted
}
