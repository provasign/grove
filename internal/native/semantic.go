package native

import (
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/provasign/astkit/textmask"
	"github.com/provasign/grove/internal/core"
)

var (
	lexCallRe  = regexp.MustCompile(`([A-Za-z_$][A-Za-z0-9_$]*)\s*\(`)
	lexIdentRe = regexp.MustCompile(`[A-Za-z_$][A-Za-z0-9_$]*`)
)

// splitNominalTypeList splits a declaration's comma-separated base list while
// ignoring commas nested in generic arguments or constructor calls. It returns
// the source-level name without generic/argument suffixes.
func splitNominalTypeList(list string) []string {
	var out []string
	start, depth := 0, 0
	for i := 0; i <= len(list); i++ {
		if i < len(list) {
			switch list[i] {
			case '<', '(', '[':
				depth++
			case '>', ')', ']':
				if depth > 0 {
					depth--
				}
			}
		}
		if i < len(list) && (list[i] != ',' || depth != 0) {
			continue
		}
		part := strings.TrimSpace(list[start:i])
		start = i + 1
		if j := strings.IndexAny(part, "<("); j >= 0 {
			part = strings.TrimSpace(part[:j])
		}
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func balancedSuffixEnd(text string, open, close byte) int {
	if text == "" || text[0] != open {
		return 0
	}
	depth := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

func inheritanceClause(text, keyword string, stops ...string) []string {
	i := nominalKeyword(text, keyword)
	if i < 0 {
		return nil
	}
	rest := strings.TrimLeft(text[i+len(keyword):], " \t\r\n")
	end, depth := len(rest), 0
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			if depth > 0 {
				depth--
			}
		case '{':
			if depth == 0 {
				end = i
				i = len(rest)
			}
		default:
			if depth == 0 {
				for _, stop := range stops {
					if nominalWordAt(rest, i, stop) {
						end = i
						i = len(rest)
						break
					}
				}
			}
		}
	}
	return splitNominalTypeList(rest[:end])
}

// nominalKeyword finds a keyword of the declaration itself, not one in type
// arguments or parameters: `implements Iterable<? extends Entry>`.
func nominalKeyword(text, keyword string) int {
	depth := 0
	for i := 0; i+len(keyword) <= len(text); i++ {
		switch text[i] {
		case '<', '(', '[':
			depth++
		case '>', ')', ']':
			depth = max(depth-1, 0)
		}
		if depth == 0 && nominalWordAt(text, i, keyword) {
			return i
		}
	}
	return -1
}

func nominalWordAt(text string, offset int, word string) bool {
	if offset < 0 || offset+len(word) > len(text) || text[offset:offset+len(word)] != word {
		return false
	}
	isIdent := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
	}
	return (offset == 0 || !isIdent(text[offset-1])) &&
		(offset+len(word) == len(text) || !isIdent(text[offset+len(word)]))
}

func lexicalSemanticEdges(symbols []core.SymbolRecord, languages map[string]bool, callConfidence, typeConfidence float64) []core.Edge {
	byFile := map[string][]core.SymbolRecord{}
	for _, symbol := range symbols {
		if languages[symbol.Language] {
			byFile[symbol.FilePath] = append(byFile[symbol.FilePath], symbol)
		}
	}
	var edges []core.Edge
	seen := map[string]bool{}
	add := func(edge core.Edge) {
		key := edge.From + "\x00" + string(edge.Type) + "\x00" + edge.To
		if seen[key] {
			return
		}
		seen[key] = true
		edges = append(edges, edge)
	}
	for _, caller := range symbols {
		if !languages[caller.Language] || caller.RawText == "" || !callableKind(caller.Kind) {
			continue
		}
		// Mask and tokenize once per caller instead of compiling a regex
		// and re-masking the body for every (caller, target) pair.
		stripped := maskCode(caller.Language, caller.RawText)
		callNames := map[string]bool{}
		for _, m := range lexCallRe.FindAllStringSubmatch(stripped, -1) {
			callNames[m[1]] = true
		}
		identNames := map[string]bool{}
		for _, token := range lexIdentRe.FindAllString(stripped, -1) {
			identNames[token] = true
		}
		for _, target := range byFile[caller.FilePath] {
			if target.ID == caller.ID {
				continue
			}
			if callableKind(target.Kind) && callNames[target.Name] {
				add(symbolEdge(caller, target, core.EdgeCalls, callConfidence))
			}
			if typeKind(target.Kind) && identNames[target.Name] {
				add(symbolEdge(caller, target, core.EdgeUsesType, typeConfidence))
			}
		}
	}
	return edges
}

func callableKind(kind core.SymbolKind) bool {
	return kind == core.KindFunction || kind == core.KindMethod || kind == core.KindConstructor
}

func typeKind(kind core.SymbolKind) bool {
	switch kind {
	case core.KindClass, core.KindInterface, core.KindType, core.KindEnum, core.KindStruct, core.KindTrait:
		return true
	default:
		return false
	}
}

// Pattern cache: the per-language analyzers call containsTypeToken inside
// (symbol × candidate) loops; compiling a fresh regex per probe dominated
// their cost.
var (
	patternCacheMu    sync.Mutex
	tokenPatternCache = map[string]*regexp.Regexp{}
)

func cachedPattern(cache map[string]*regexp.Regexp, name, prefix, suffix string) *regexp.Regexp {
	patternCacheMu.Lock()
	defer patternCacheMu.Unlock()
	if p, ok := cache[name]; ok {
		return p
	}
	p := regexp.MustCompile(prefix + regexp.QuoteMeta(name) + suffix)
	cache[name] = p
	return p
}

// identTokenRe extracts identifier-shaped tokens for typeTokensIn.
var identTokenRe = regexp.MustCompile(`[A-Za-z_$][A-Za-z0-9_$]*`)

// Type-use passes tokenize the masked body ONCE (typeTokensIn) and look tokens up,
// replacing the per-(symbol, type-name) regex scans that made the java/
// csharp/php analyzers quadratic (285s on a 1.2k-file repo — never noticed
// while the 5s timeout killed them before completion).
// asciiIdentRe: names the token pass can find. Anything else (unicode,
// dotted, generic) falls back to the per-name regex scan — the quadratic
// only bit when EVERY name took that path; the slow set is normally empty.
var asciiIdentRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// slowTypeNames returns the type names typeTokensIn cannot surface.
// Synthetic names ("<anonymous@38:13>") never occur in source text: guava's
// 4,935 anonymous classes made every method body take 4,935 regex scans
// (513s of a 530s cold index).
func slowTypeNames(typesByName map[string][]core.SymbolRecord) []string {
	var out []string
	for name := range typesByName {
		if strings.HasPrefix(name, "<") {
			continue
		}
		if !asciiIdentRe.MatchString(name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// typeTokensIn returns the distinct identifier tokens of masked (see
// maskCode).
func typeTokensIn(masked string) map[string]bool {
	tokens := map[string]bool{}
	for _, t := range identTokenRe.FindAllString(masked, -1) {
		tokens[t] = true
	}
	return tokens
}

// containsTypeToken reports whether name occurs as a whole token in masked
// (see maskCode).
func containsTypeToken(masked, name string) bool {
	if name == "" {
		return false
	}
	return cachedPattern(tokenPatternCache, name, `\b`, `\b`).MatchString(masked)
}

// maskCode blanks the comments and string/char literals of a symbol snippet
// (lexed as code from byte 0) so this package's text passes never read prose or
// literal text as a type, call or clause. Offsets and newlines are kept.
// Every regex or token scan over RawText, Signature or file content in this
// package must run on masked text: native edges carry 0.9+ confidence, so a
// comment-derived one is the worst kind of wrong edge.
func maskCode(lang, src string) string {
	if !textmask.Supported(lang) {
		lang = "c" // unknown languages get the generic C-style lexer
	}
	return textmask.Mask(lang, src)
}

// maskedDeclHeader returns a type declaration's header — annotations or
// attributes, modifiers, name, type parameters and base clauses — masked and
// with whitespace runs collapsed to one space: the masked RawText up to the
// first `{` or `;` outside parentheses and brackets (annotation arguments
// like `@A({1})` and attribute arguments may hold braces). Without RawText it
// falls back to the masked Signature. The header never includes member
// bodies, so a comment after the brace (`class A { // extends B`) is out of
// reach twice over.
func maskedDeclHeader(lang string, symbol core.SymbolRecord) string {
	text := symbol.RawText
	if text == "" {
		text = symbol.Signature
	}
	// A class RawText can be a whole file; the header is almost always in
	// the first few KB. The mask is a forward lexer, so masking a prefix
	// gives the prefix of the full mask.
	if len(text) > declHeaderProbe {
		if header, ok := declHeaderCut(maskCode(lang, text[:declHeaderProbe])); ok {
			return header
		}
	}
	header, _ := declHeaderCut(maskCode(lang, text))
	return header
}

const declHeaderProbe = 4096

// declHeaderCut cuts masked at its first `{` or `;` outside () and [] and
// collapses whitespace; ok is false when there is no such cut.
func declHeaderCut(masked string) (string, bool) {
	depth := 0
	for i := 0; i < len(masked); i++ {
		switch masked[i] {
		case '(', '[':
			depth++
		case ')', ']':
			if depth > 0 {
				depth--
			}
		case '{', ';':
			if depth == 0 {
				return strings.Join(strings.Fields(masked[:i]), " "), true
			}
		}
	}
	return strings.Join(strings.Fields(masked), " "), false
}
