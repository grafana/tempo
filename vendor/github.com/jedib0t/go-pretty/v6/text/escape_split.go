package text

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// escSeqsMayHoldSpace returns false if every escape sequence in str is a plain
// CSI sequence (like a color), which ends at its first letter and so can never
// have whitespace in it. Text like that can be split at its whitespace with no
// regard for its escape sequences, which is a lot faster than tokenizing it.
// Any other escape sequence (an OSC title or link, a DCS payload, a CSI with
// intermediate bytes like "\x1b[2 q", ...) may have whitespace in it that does
// not separate words.
func escSeqsMayHoldSpace(str string) bool {
	for {
		idx := strings.IndexByte(str, byte(EscapeStartRune))
		if idx < 0 || idx+1 == len(str) {
			return false
		}
		str = str[idx+1:]
		if str[0] != EscapeStartRuneCSI {
			return true
		}
		// skip the parameter bytes; the next byte must be the final one
		end := 1
		for end < len(str) && str[end] >= 0x30 && str[end] <= 0x3f {
			end++
		}
		if end == len(str) {
			return false
		}
		if str[end] < 0x40 || str[end] > 0x7e {
			return true
		}
		str = str[end+1:]
	}
}

// expandTabs replaces every tab in str with four spaces, except for the ones
// inside escape sequences.
func expandTabs(str string) string {
	if !strings.ContainsRune(str, '\t') {
		return str
	}
	if !escSeqsMayHoldSpace(str) {
		return strings.ReplaceAll(str, "\t", "    ")
	}
	var out strings.Builder
	for len(str) > 0 {
		token, rest, escape := escSeqToken(str)
		str = rest
		if !escape && token == "\t" {
			out.WriteString("    ")
		} else {
			out.WriteString(token)
		}
	}
	return out.String()
}

// splitParagraphs splits str at every separator that is not inside an escape
// sequence.
func splitParagraphs(str, separator string) []string {
	if !escSeqsMayHoldSpace(str) {
		return strings.Split(str, separator)
	}
	var paragraphs []string
	var paragraph strings.Builder
	for len(str) > 0 {
		token, rest, escape := escSeqToken(str)
		if !escape && strings.HasPrefix(str, separator) {
			paragraphs = append(paragraphs, paragraph.String())
			paragraph.Reset()
			str = str[len(separator):]
		} else {
			paragraph.WriteString(token)
			str = rest
		}
	}
	return append(paragraphs, paragraph.String())
}

// fieldsWithEscSeqs splits str into its words at its whitespace, as
// strings.Fields does, with regard for the escape sequences in it:
//   - whitespace inside an escape sequence does not separate words
//   - escape sequences with whitespace on both sides are not a word of their
//     own. Such a word has no width, and yet is joined to the words around it
//     with a space on either side when the words are put back together; that
//     leaves more spaces in the text than it would have without the escape
//     sequences. They go with the word that follows them instead, or with the
//     last word when none follows.
func fieldsWithEscSeqs(str string) []string {
	if strings.IndexByte(str, byte(EscapeStartRune)) < 0 {
		return strings.Fields(str)
	}
	if escSeqsMayHoldSpace(str) {
		return escSeqFields(str)
	}
	return attachCSIOnlyFields(strings.Fields(str))
}

// attachCSIOnlyFields attaches the fields that are nothing but escape
// sequences to the fields next to them; see fieldsWithEscSeqs. The fields have
// to be from text where every escape sequence is a plain CSI sequence (see
// escSeqsMayHoldSpace), which lets them be told apart without tokenizing them.
// The fields are modified in place.
func attachCSIOnlyFields(fields []string) []string {
	words, escSeqs := fields[:0], ""
	for _, field := range fields {
		if isCSIOnly(field) {
			escSeqs += field
			continue
		}
		if escSeqs != "" {
			field, escSeqs = escSeqs+field, ""
		}
		words = append(words, field)
	}
	return attachTrailingEscSeqs(words, escSeqs)
}

// attachTrailingEscSeqs attaches the escape sequences found after the last
// word to that word; they are a word of their own only when there is no other.
func attachTrailingEscSeqs(words []string, escSeqs string) []string {
	if escSeqs == "" {
		return words
	}
	if len(words) == 0 {
		return append(words, escSeqs)
	}
	words[len(words)-1] += escSeqs
	return words
}

// isCSIOnly returns true if str is made of nothing but escape sequences, given
// that every escape sequence in it is a plain CSI sequence (see
// escSeqsMayHoldSpace).
func isCSIOnly(str string) bool {
	for len(str) > 0 {
		if str[0] != byte(EscapeStartRune) {
			return false
		}
		// skip the ESC, the "[", and the parameter bytes; the next byte is the
		// final one, unless the text ends before the sequence does
		end := 2
		for end < len(str) && str[end] >= 0x30 && str[end] <= 0x3f {
			end++
		}
		if end >= len(str) {
			return true
		}
		str = str[end+1:]
	}
	return true
}

// escSeqFields is fieldsWithEscSeqs for text with escape sequences that may
// have whitespace in them (like an OSC title or link), which has to be
// tokenized to find the whitespace that does separate words.
func escSeqFields(str string) []string {
	var words []string
	// the escape sequences seen since the last word, where the field being
	// looked at starts, and whether it has any visible text in it so far
	escSeqs, start, visible := "", 0, false
	for idx := 0; idx < len(str); {
		token, _, escape := escSeqToken(str[idx:])
		if r, _ := utf8.DecodeRuneInString(token); !escape && unicode.IsSpace(r) {
			if visible {
				words = append(words, escSeqs+str[start:idx])
				escSeqs = ""
			} else {
				escSeqs += str[start:idx]
			}
			start, visible = idx+len(token), false
		} else if !escape {
			visible = true
		}
		idx += len(token)
	}
	if visible {
		return append(words, escSeqs+str[start:])
	}
	return attachTrailingEscSeqs(words, escSeqs+str[start:])
}

// escapeWords splits text at the runes for which split returns true, except for
// the ones inside escape sequences, and returns the words along with how many
// separators there were. An escape sequence between two separators is a word
// of its own, as it is when justifyText splits text without whitespace in its
// escape sequences; unlike in fieldsWithEscSeqs, which attaches it to a word
// next to it.
func escapeWords(text string, split func(rune) bool) ([]string, int) {
	var words []string
	start, numSpaces := 0, 0
	for idx := 0; idx < len(text); {
		token, _, escape := escSeqToken(text[idx:])
		r, _ := utf8.DecodeRuneInString(token)
		if !escape && split(r) {
			numSpaces++
			if idx > start {
				words = append(words, text[start:idx])
			}
			start = idx + len(token)
		}
		idx += len(token)
	}
	if start < len(text) {
		words = append(words, text[start:])
	}
	return words, numSpaces
}

// escSeqToken returns the first token in str, which must not be empty: a whole
// escape sequence, or else a single rune of text.
func escSeqToken(str string) (token, rest string, escape bool) {
	if str[0] != byte(EscapeStartRune) {
		_, size := utf8.DecodeRuneInString(str)
		return str[:size], str[size:], false
	}
	// The parser also resets its state after its size limit. Find actual OSC 8
	// terminators here so a reset cannot split a URL into visible text.
	if strings.HasPrefix(str, escapeStartConcealOSI) {
		for idx := len(escapeStartConcealOSI); idx < len(str); idx++ {
			if str[idx] == '\a' {
				return str[:idx+1], str[idx+1:], true
			}
			if str[idx] == byte(EscapeStartRune) && idx+1 < len(str) && str[idx+1] == '\\' {
				return str[:idx+2], str[idx+2:], true
			}
		}
		return str, "", true
	}
	parser := EscSeqParser{skipParse: true}
	for idx, r := range str {
		if !parser.ParseRune(r) {
			// the rune is text: the escape sequence was over without it
			return str[:idx], str[idx:], true
		}
		if !parser.InSequence() {
			_, size := utf8.DecodeRuneInString(str[idx:])
			end := idx + size
			return str[:end], str[end:], true
		}
	}
	return str, "", true
}
