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
func (v *verifier) sentence(content string) string {
	var b strings.Builder
	last, dropped := 0, false
	strip := func(gap string, atSentenceEnd bool) {
		out := stripTokens(gap, atSentenceEnd)
		dropped = dropped || out != gap
		b.WriteString(out)
	}
	for _, m := range citationToken.FindAllStringSubmatchIndex(content, -1) {
		key := strings.ToLower(content[m[2]:m[3]]) + ":" + content[m[4]:m[5]] + ":" + content[m[6]:m[7]]
		c, ok := v.allowed[key]
		if !ok || !canonical(content[m[4]:m[5]], content[m[6]:m[7]]) {
			continue
		}
		strip(content[last:m[0]], false)
		b.WriteString("[" + key + "]")
		if !v.seen[key] {
			v.seen[key] = true
			v.cited = append(v.cited, c)
		}
		last = m[1]
	}
	strip(content[last:], true)
	if !dropped {
		return b.String()
	}
	out := strings.TrimFunc(b.String(), isInlineBlank)
	switch {
	case strings.Contains(out, UnsourcedMark):
		return out
	case out == "":
		return UnsourcedMark
	default:
		return out + " " + UnsourcedMark
	}
}

// stripTokens drops every citation token of gap, and every token a drop joins.
// A token followed by a blank, a punctuation mark or the sentence's end goes
// with the blanks before it. The others go alone, once none of those is left.
func stripTokens(gap string, atSentenceEnd bool) string {
	for {
		found := citationToken.FindAllStringIndex(gap, -1)
		if len(found) == 0 {
			return gap
		}
		var b strings.Builder
		last := 0
		for _, m := range found {
			next, _ := utf8.DecodeRuneInString(gap[m[1]:])
			if m[1] == len(gap) && atSentenceEnd || m[1] < len(gap) && (isInlineBlank(next) || strings.ContainsRune(",.;:!?)", next)) {
				b.WriteString(strings.TrimRightFunc(gap[last:m[0]], isInlineBlank))
				last = m[1]
			}
		}
		if last == 0 {
			gap = citationToken.ReplaceAllLiteralString(gap, "")
			continue
		}
		b.WriteString(gap[last:])
		gap = b.String()
	}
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
