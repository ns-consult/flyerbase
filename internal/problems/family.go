package problems

import (
	"strings"
	"unicode"
)

// familyWords are, for each model family, the words that name one of its
// models or its vendor. Models of one family share their training's blind
// spots, so the lock assistant attacks specs written with another family
// (issue #344).
var familyWords = map[string][]string{
	"anthropic": {"anthropic", "claude"},
	"openai":    {"openai", "gpt", "chatgpt", "codex", "o1", "o3", "o4"},
	"google":    {"gemini", "gemma"},
	"meta":      {"llama"},
	"mistral":   {"mistral", "mixtral", "codestral", "devstral", "magistral", "ministral"},
	"xai":       {"grok"},
	"deepseek":  {"deepseek"},
	"alibaba":   {"qwen", "qwq"},
	"moonshot":  {"kimi", "moonshot"},
	"zhipu":     {"glm", "chatglm"},
}

// ModelFamily is the family of the model a revision names, such as
// anthropic for claude-sonnet-5 or openai for gpt-5.1-codex: the family of
// the words in it that name a model or its vendor, where a word may run on
// into a version number, as in llama3. It is empty when no word names a
// family, as for "undeclared" or a house agent's deployment revision such
// as extractor-r1, and when words name two families.
func ModelFamily(revision string) string {
	family := ""
	words := strings.FieldsFunc(strings.ToLower(revision), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, w := range words {
		f := familyOfWord(w)
		if f == "" {
			continue
		}
		if family != "" && family != f {
			return ""
		}
		family = f
	}
	return family
}

func familyOfWord(w string) string {
	for f, names := range familyWords {
		for _, name := range names {
			if rest, ok := strings.CutPrefix(w, name); ok && (rest == "" || rest[0] >= '0' && rest[0] <= '9') {
				return f
			}
		}
	}
	return ""
}
