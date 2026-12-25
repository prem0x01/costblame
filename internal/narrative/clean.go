package narrative

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
)

// ErrUnsafe means a reply was thrown away because it had something in it that an
// explanation never needs. Pull request titles and file names are written by
// anyone who can open a pull request, and could talk the model into adding it.
var ErrUnsafe = errors.New("the AI's reply contained a link or a mention, so it was not used")

var errEmpty = errors.New("the AI's reply was empty")

// maxReply is the longest explanation kept, in characters.
const maxReply = 700

var (
	thinkRE = regexp.MustCompile(`(?is)<think(?:ing)?>.*?</think(?:ing)?>`) // local reasoning models print these
	// A scheme, an address, markup or a markdown link. Chat and mail apps turn
	// bare domains into links too, hence the common endings.
	linkRE = regexp.MustCompile(`(?i)://|\bwww\.|\bmailto:|\]\s*\(|<[a-z!/@#]|` +
		`\b[a-z0-9-]+\.(?:com|net|org|io|dev|app|ai|co|me|info|biz|xyz|top|site|online|link|click|live|page|shop|store|cloud|gg|ly|cc|tk|ru|cn|zip|mov)\b(?:[^.\w-]|\.?$|\.\s)|` +
		`\b[a-z0-9-]+\.[a-z]{2,}/`)
	dotNetRE  = regexp.MustCompile(`(?i)\b(asp|ado|vb)\.net\b`) // a product, not an address
	mentionRE = regexp.MustCompile(`@[\p{L}\p{N}_.-]*`)
)

// clean turns a reply into plain text that is safe to show and send, or refuses it.
func clean(s, author string) (string, error) {
	s = thinkRE.ReplaceAllString(s, " ")
	s = strings.NewReplacer("**", "", "`", "", "\u2014", ", ").Replace(plain(s))
	s = strings.ReplaceAll(strings.Join(strings.Fields(s), " "), " , ", ", ")
	if s == "" {
		return "", errEmpty
	}
	if linkRE.MatchString(dotNetRE.ReplaceAllString(s, "$1")) {
		return "", ErrUnsafe
	}
	for _, m := range mentionRE.FindAllString(s, -1) {
		if name := strings.TrimRight(m[1:], ".-"); author == "" || !strings.EqualFold(name, strings.TrimPrefix(author, "@")) {
			return "", ErrUnsafe
		}
	}
	if r := []rune(s); len(r) > maxReply {
		s = string(r[:maxReply])
		i := strings.LastIndexAny(s, ".!?")
		if i < maxReply/4 {
			return "", errors.New("the AI's reply was far too long")
		}
		s = s[:i+1]
	}
	return s, nil
}

// plain drops characters nobody can see (control characters, text direction
// overrides, zero-width and tag characters), which can hide instructions from a
// person but not from a model. Line breaks become spaces.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case r == unicode.ReplacementChar || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs):
			return -1
		}
		return r
	}, s)
}

// field prepares outside text for the prompt.
func field(s string, max int) string {
	s = strings.Join(strings.Fields(plain(s)), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "..."
	}
	return s
}
