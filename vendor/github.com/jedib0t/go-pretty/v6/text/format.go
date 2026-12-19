package text

import (
	"strings"
	"unicode"
)

// Format lets you transform the text in supported methods while keeping escape
// sequences in the string intact and untouched.
type Format int

// Format enumerations
const (
	FormatDefault Format = iota // default_Case
	FormatLower                 // lower
	FormatTitle                 // Title
	FormatUpper                 // UPPER
)

// Apply converts the text as directed.
func (tc Format) Apply(text string) string {
	switch tc {
	case FormatLower:
		return formatText(text, strings.ToLower)
	case FormatTitle:
		return toTitle(text)
	case FormatUpper:
		return formatText(text, strings.ToUpper)
	default:
		return text
	}
}

func toTitle(text string) string {
	// prev is shared by all the calls to toTitleRune, so that the escape
	// sequences between the runs of text do not start a new word
	prev := ' '
	toTitleRune := func(r rune) rune {
		previous := prev
		prev = r
		if isSeparator(previous) {
			return unicode.ToUpper(r)
		}
		return r
	}
	return formatText(text, func(run string) string {
		return strings.Map(toTitleRune, run)
	})
}

// formatText applies format to each run of visible text in the given text, in
// order, and copies the escape sequences between the runs as they are.
func formatText(text string, format func(string) string) string {
	if !strings.ContainsRune(text, EscapeStartRune) {
		return format(text)
	}

	var out strings.Builder
	out.Grow(len(text))
	esp := EscSeqParser{skipParse: true}
	runStart, runIsEscSeq := 0, false
	endRun := func(runEnd int) {
		if runIsEscSeq {
			out.WriteString(text[runStart:runEnd])
		} else if runStart < runEnd {
			out.WriteString(format(text[runStart:runEnd]))
		}
		runStart = runEnd
	}
	for idx, r := range text {
		if isEscSeq := esp.ParseRune(r); isEscSeq != runIsEscSeq {
			endRun(idx)
			runIsEscSeq = isEscSeq
		}
	}
	endRun(len(text))
	return out.String()
}

// isSeparator returns true if the given rune is a separator. This function is
// lifted straight out of the standard library @ strings/strings.go.
func isSeparator(r rune) bool {
	// ASCII alphanumerics and underscore are not separators
	if r <= 0x7F {
		switch {
		case '0' <= r && r <= '9':
			return false
		case 'a' <= r && r <= 'z':
			return false
		case 'A' <= r && r <= 'Z':
			return false
		case r == '_':
			return false
		}
		return true
	}
	// Letters and digits are not separators
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return false
	}
	// Otherwise, all we can do for now is treat spaces as separators.
	return unicode.IsSpace(r)
}
