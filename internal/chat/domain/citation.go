package domain

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Citation is one knowledge chunk a reply cites inline as [source:revision:seq].
type Citation struct {
	ID       string `json:"id"`
	SourceID string `json:"source_id"`
	Revision int    `json:"revision"`
	Seq      int    `json:"seq"`
	Title    string `json:"title"`
}

// UnsourcedMark ends a sentence whose citation was dropped.
const UnsourcedMark = "[unsourced]"

// citationToken is any citation-shaped token with a UUID source. chat.strip_unread_citations
// in the chat migration uses the same pattern and the same sentence rules.
var citationToken = regexp.MustCompile(`\[([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}):([0-9]+):([0-9]+)\]`)

// FormatCitationID is the id a reply cites a chunk by; sourceID is lowercase.
func FormatCitationID(sourceID string, revision, seq int) string {
	return sourceID + ":" + strconv.Itoa(revision) + ":" + strconv.Itoa(seq)
}

// VerifyCitations keeps the citations of text that allowed holds, keyed by
// FormatCitationID, in lowercase. Every other UUID citation is dropped and its
// sentence marked UnsourcedMark once. cited lists the kept chunks once each, in
// the order text first cites them.
func VerifyCitations(text string, allowed map[string]Citation) (string, []Citation) {
	if text == "" {
		return "", nil
	}
	v := verifier{allowed: allowed, seen: map[string]bool{}}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		var b strings.Builder
		for line != "" {
			lead, content, term, rest := nextSentence(line)
			b.WriteString(lead)
			b.WriteString(v.sentence(content))
			b.WriteString(term)
			line = rest
		}
		lines[i] = b.String()
	}
	return strings.Join(lines, "\n"), v.cited
}

type verifier struct {
	allowed map[string]Citation
	seen    map[string]bool
	cited   []Citation
}

// sentence checks the citations of one sentence without its terminal
// punctuation. Only a token text itself holds can be kept: the text between
// kept tokens is stripped on its own, so what a drop joins is never a citation.
// A sentence that loses none stays as it is, marks included.
func (v *verifier) sentence(content string) string {
	found := citationToken.FindAllStringSubmatchIndex(content, -1)
	var kept [][]int
	var keys []string
	for _, m := range found {
		key := strings.ToLower(content[m[2]:m[3]]) + ":" + content[m[4]:m[5]] + ":" + content[m[6]:m[7]]
		c, ok := v.allowed[key]
		if !ok || !canonical(content[m[4]:m[5]], content[m[6]:m[7]]) {
			continue
		}
		kept, keys = append(kept, m), append(keys, key)
		if !v.seen[key] {
			v.seen[key] = true
			v.cited = append(v.cited, c)
		}
	}
	dropped := len(kept) < len(found)
	var b strings.Builder
	write := func(gap string, atSentenceEnd bool) {
		if dropped {
			gap = stripTokens(gap, atSentenceEnd)
		}
		b.WriteString(gap)
	}
	last := 0
	for i, m := range kept {
		write(content[last:m[0]], false)
		b.WriteString("[" + keys[i] + "]")
		last = m[1]
	}
	write(content[last:], true)
	if !dropped {
		return b.String()
	}
	out := strings.TrimFunc(b.String(), isInlineBlank)
	if out == "" {
		return UnsourcedMark
	}
	return out + " " + UnsourcedMark
}

// stripTokens drops every citation token and UnsourcedMark of gap, and every
// one a drop joins. A mark goes with the blanks before it, and so does a token
// that a blank, a punctuation mark or the sentence's end then follows. It
// reads gap once, from its end, so what follows a token is already final.
func stripTokens(gap string, atSentenceEnd bool) string {
	out := make([]byte, len(gap))
	start := len(gap) // out[start:] is the text kept so far
	var closing []int // each ] in it with no [ before it
	for i := len(gap) - 1; i >= 0; i-- {
		start--
		out[start] = gap[i]
		if gap[i] == ']' {
			closing = append(closing, start)
		}
		if gap[i] != '[' || len(closing) == 0 {
			continue
		}
		end := closing[len(closing)-1] + 1
		mark := string(out[start:end]) == UnsourcedMark
		if !mark && !citationToken.Match(out[start:end]) {
			closing = closing[:0] // a token holds no [ of its own
			continue
		}
		closing = closing[:len(closing)-1]
		start = end
		next, _ := utf8.DecodeRune(out[start:])
		if mark || start == len(out) && atSentenceEnd || start < len(out) && (isInlineBlank(next) || strings.ContainsRune(",.;:!?)", next)) {
			i = len(strings.TrimRightFunc(gap[:i], isInlineBlank))
		}
	}
	return string(out[start:])
}

// canonical holds for a revision of 1 or more and a seq of 0 or more, both
// without leading zeros and within int.
func canonical(rev, seq string) bool {
	if rev[0] == '0' || (seq[0] == '0' && len(seq) > 1) {
		return false
	}
	_, revErr := strconv.Atoi(rev)
	_, seqErr := strconv.Atoi(seq)
	return revErr == nil && seqErr == nil
}

// isInlineBlank holds for the blanks within a line. ws_class and ws_chars in
// chat.strip_unread_citations list the same runes.
func isInlineBlank(r rune) bool { return r != '\n' && unicode.IsSpace(r) }

func isTerminal(c byte) bool { return c == '.' || c == '!' || c == '?' }

// nextSentence splits the first sentence off a line: its leading blanks, its
// content, and the run of . ! ? that ends it before a blank or the line's end.
func nextSentence(line string) (lead, content, term, rest string) {
	content = strings.TrimLeftFunc(line, isInlineBlank)
	lead, line = line[:len(line)-len(content)], content
	for i := 0; i < len(line); {
		if !isTerminal(line[i]) {
			i++
			continue
		}
		j := i
		for j < len(line) && isTerminal(line[j]) {
			j++
		}
		if next, _ := utf8.DecodeRuneInString(line[j:]); j == len(line) || isInlineBlank(next) {
			return lead, line[:i], line[i:j], line[j:]
		}
		i = j
	}
	return lead, line, "", ""
}

// ByteRange is the half-open byte interval [Start, End) of a page read.
type ByteRange struct {
	Start, End int
}

// BytesCovered reports whether ranges together cover [0, total).
func BytesCovered(ranges []ByteRange, total int) bool {
	sorted := append([]ByteRange(nil), ranges...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })
	covered := 0
	for _, r := range sorted {
		if r.Start > covered {
			return false
		}
		covered = max(covered, r.End)
	}
	return covered >= total
}
