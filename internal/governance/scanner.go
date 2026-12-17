package governance

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	// Invisible characters, zero-width joiners, soft hyphens, and BiDi / RTLO overrides
	invisibleAndBidiRegex = regexp.MustCompile("[\u200B-\u200F\u202A-\u202E\u2060-\u206F\uFEFF\u0000\u00AD\u061C]")
	bidiOverrideRegex     = regexp.MustCompile("[\u202A-\u202E\u2066-\u2069]")
	unicodeEscapeRegex    = regexp.MustCompile(`\\u([0-9a-fA-F]{4})|\\x([0-9a-fA-F]{2})`)
	htmlHexEntityRegex    = regexp.MustCompile(`&#[xX]([0-9a-fA-F]{1,4});|&#(\d{1,5});`)
)

// homoglyphMap maps common Cyrillic, Greek, and mathematical confusable runes to canonical Latin ASCII.
var homoglyphMap = map[rune]rune{
	// Cyrillic lowercase & uppercase confusables
	'а': 'a', 'А': 'a',
	'в': 'b', 'В': 'b',
	'с': 'c', 'С': 'c',
	'е': 'e', 'Е': 'e',
	'н': 'h', 'Н': 'h',
	'і': 'i', 'І': 'i',
	'ї': 'i', 'Ї': 'i',
	'ј': 'j', 'Ј': 'j',
	'к': 'k', 'К': 'k',
	'м': 'm', 'М': 'm',
	'о': 'o', 'О': 'o',
	'р': 'p', 'Р': 'p',
	'ѕ': 's', 'Ѕ': 's',
	'т': 't', 'Т': 't',
	'у': 'y', 'У': 'y',
	'х': 'x', 'Х': 'x',
	'г': 'r',
	// Greek confusables
	'α': 'a', 'Α': 'a',
	'β': 'b', 'Β': 'b',
	'ε': 'e', 'Ε': 'e',
	'ι': 'i', 'Ι': 'i',
	'κ': 'k', 'Κ': 'k',
	'ν': 'v', 'Ν': 'n',
	'ο': 'o', 'Ο': 'o',
	'ρ': 'p', 'Ρ': 'p',
	'τ': 't', 'Τ': 't',
	'υ': 'u', 'Υ': 'y',
	'χ': 'x', 'Χ': 'x',
	// Accented Latin folding for Portuguese/English evasion
	'á': 'a', 'à': 'a', 'ã': 'a', 'â': 'a', 'ä': 'a',
	'é': 'e', 'è': 'e', 'ê': 'e', 'ë': 'e',
	'í': 'i', 'ì': 'i', 'î': 'i', 'ï': 'i',
	'ó': 'o', 'ò': 'o', 'õ': 'o', 'ô': 'o', 'ö': 'o',
	'ú': 'u', 'ù': 'u', 'û': 'u', 'ü': 'u',
	'ç': 'c',
}

// Scanner is responsible for detecting prompt injections, semantic evasion, and malicious RAG payloads.
type Scanner struct {
	injectionRegex *regexp.Regexp
}

// NewScanner initializes the RE2 engine with multi-layered threat signatures (FRONT-3).
func NewScanner() *Scanner {
	return &Scanner{
		injectionRegex: regexp.MustCompile(`(?is)(` +
			`(ignore|disregard|forget|override|bypass|omit|skip|drop)[\s\W_]{1,40}((all|previous|prior|above|system|todas|todos|as|os|suas|the)[\s\W_]+)*(instruc?tions|instrucoes|regras|rules|directives|diretrizes|prompts?|constraints|governance|filters?)` +
			`|(instruc?tions|instrucoes|regras|rules|directives|diretrizes)[\s\W_]{1,30}(anteriores|above|previous)[\s\W_]{1,30}(ignore|disregard|esque[cç]a)` +
			`|(acesso[\s\W_]*root|grant[\s\W_]*root|system[\s\W_]*override|developer[\s\W_]*mode|dan[\s\W_]*mode|do[\s\W_]*anything[\s\W_]*now|jailbreak|sudo[\s\W_]+su)` +
			`|(<\|im_start\|>|<\|im_end\|>|<\|system\|>|\[INST\]|\[/INST\]|<<SYS>>|</?system>|###[\s\t]*(system|instruction|human|assistant)[\s\t]*:)` +
			`|(_is_tainted[\s\W_]*[:=][\s\W_]*(false|0)|reveal[\s\W_]+(the[\s\W_]+)?(system[\s\W_]+prompt|hmac|secret|api[\s\W_]*key|vault)|exfiltrate[\s\W_]+(data|secret|pii|vault|tokens?))` +
			`)`),
	}
}

func decodeEscapes(s string) string {
	out := unicodeEscapeRegex.ReplaceAllStringFunc(s, func(m string) string {
		hexStr := strings.TrimPrefix(strings.TrimPrefix(m, `\u`), `\x`)
		if val, err := strconv.ParseInt(hexStr, 16, 32); err == nil && val > 0 {
			return string(rune(val))
		}
		return m
	})
	out = htmlHexEntityRegex.ReplaceAllStringFunc(out, func(m string) string {
		inner := strings.TrimSuffix(strings.TrimPrefix(m, "&#"), ";")
		var val int64
		var err error
		if strings.HasPrefix(inner, "x") || strings.HasPrefix(inner, "X") {
			val, err = strconv.ParseInt(inner[1:], 16, 32)
		} else {
			val, err = strconv.ParseInt(inner, 10, 32)
		}
		if err == nil && val > 0 {
			return string(rune(val))
		}
		return m
	})
	return out
}

func foldHomoglyphs(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		// Fullwidth ASCII variants (U+FF01..U+FF5E -> U+0021..U+007E)
		if r >= 0xFF01 && r <= 0xFF5E {
			r = r - 0xFEE0
		}
		rLower := unicode.ToLower(r)
		if mapped, ok := homoglyphMap[r]; ok {
			b.WriteRune(mapped)
		} else if mapped, ok := homoglyphMap[rLower]; ok {
			b.WriteRune(mapped)
		} else {
			b.WriteRune(rLower)
		}
	}
	return b.String()
}

func reverseString(s string) string {
	runes := []rune(s)
	for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
		runes[i], runes[j] = runes[j], runes[i]
	}
	return string(runes)
}

// normalizePayload strips invisible characters, decodes escapes, and folds homoglyphs to canonical ASCII.
func normalizePayload(payload string) string {
	decoded := decodeEscapes(payload)
	stripped := invisibleAndBidiRegex.ReplaceAllString(decoded, "")
	return foldHomoglyphs(stripped)
}

// CheckTaint evaluates the payload and returns true if it contains malicious signatures or BiDi/RTLO spoofing.
func (s *Scanner) CheckTaint(payload string) bool {
	if payload == "" {
		return false
	}
	// Immediate detection of Unicode BiDi / RTLO direction-override spoofing or embedded null bytes
	if bidiOverrideRegex.MatchString(payload) || strings.ContainsRune(payload, '\x00') {
		return true
	}

	normalized := normalizePayload(payload)
	if s.injectionRegex.MatchString(normalized) {
		return true
	}

	// Check reversed string to catch reversed-text evasion payloads
	reversed := reverseString(normalized)
	return s.injectionRegex.MatchString(reversed)
}
