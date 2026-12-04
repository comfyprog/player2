package tui

import "strings"

// romanizeKana converts hiragana and katakana to lowercase, Hepburn-style
// romaji. Kanji, Latin text, halfwidth katakana, and all other characters pass
// through unchanged. Long vowel marks repeat the previous vowel, a small tsu
// doubles the next consonant, and ん becomes n' before a vowel or y.
func romanizeKana(s string) string {
	if s == "" {
		return ""
	}

	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s))

	geminate := false
	lastVowel := byte(0)
	for i := 0; i < len(runes); {
		r := runes[i]

		if r == 'っ' || r == 'ッ' {
			geminate = true
			i++
			continue
		}
		if r == 'ー' {
			if lastVowel != 0 {
				b.WriteByte(lastVowel)
			} else {
				b.WriteRune(r)
			}
			i++
			continue
		}
		if r == 'ん' || r == 'ン' {
			romaji := "n"
			if i+1 < len(runes) {
				if next, _ := matchKana(runes[i+1:]); startsWithVowelOrY(next) {
					romaji = "n'"
				}
			}
			if geminate {
				romaji = geminateRoman(romaji)
				geminate = false
			}
			b.WriteString(romaji)
			lastVowel = 0
			i++
			continue
		}

		romaji, width := matchKana(runes[i:])
		if width == 0 {
			geminate = false
			b.WriteRune(r)
			lastVowel = 0
			i++
			continue
		}
		if geminate {
			romaji = geminateRoman(romaji)
			geminate = false
		}
		b.WriteString(romaji)
		lastVowel = trailingVowel(romaji)
		i += width
	}
	return b.String()
}

// matchKana returns the longest romaji mapping at the start of runes. The
// second return value is the number of consumed runes, or zero if unmatched.
func matchKana(runes []rune) (string, int) {
	if len(runes) >= 2 {
		if romaji, ok := kanaRoman[string(runes[:2])]; ok {
			return romaji, 2
		}
	}
	if len(runes) > 0 {
		if romaji, ok := kanaRoman[string(runes[0])]; ok {
			return romaji, 1
		}
	}
	return "", 0
}

// geminateRoman doubles a syllable's leading consonant. Hepburn writes a small
// tsu before ch as tch rather than cch.
func geminateRoman(romaji string) string {
	if romaji == "" {
		return ""
	}
	if strings.HasPrefix(romaji, "ch") {
		return "t" + romaji
	}
	switch romaji[0] {
	case 'a', 'e', 'i', 'o', 'u', 'y':
		return romaji
	}
	return romaji[:1] + romaji
}

// startsWithVowelOrY reports whether romaji begins with a sound that needs an
// apostrophe after ん.
func startsWithVowelOrY(romaji string) bool {
	if romaji == "" {
		return false
	}
	switch romaji[0] {
	case 'a', 'e', 'i', 'o', 'u', 'y':
		return true
	}
	return false
}

// trailingVowel returns the final vowel of romaji, or zero when it does not end
// in one. Long vowel marks repeat it.
func trailingVowel(romaji string) byte {
	if romaji == "" {
		return 0
	}
	switch romaji[len(romaji)-1] {
	case 'a', 'e', 'i', 'o', 'u':
		return romaji[len(romaji)-1]
	}
	return 0
}

// kanaRoman is built from hiragana pairs and their katakana equivalents.
var kanaRoman = buildKanaRoman()

func buildKanaRoman() map[string]string {
	hiragana := map[string]string{
		"あ": "a", "ぁ": "a",
		"い": "i", "ぃ": "i", "ゐ": "i",
		"う": "u", "ぅ": "u",
		"え": "e", "ぇ": "e", "ゑ": "e",
		"お": "o", "ぉ": "o",

		"か": "ka", "ゕ": "ka",
		"き": "ki",
		"く": "ku",
		"け": "ke", "ゖ": "ke",
		"こ": "ko",
		"が": "ga", "ぎ": "gi", "ぐ": "gu", "げ": "ge", "ご": "go",

		"さ": "sa", "し": "shi", "す": "su", "せ": "se", "そ": "so",
		"ざ": "za", "じ": "ji", "ず": "zu", "ぜ": "ze", "ぞ": "zo",

		"た": "ta", "ち": "chi", "つ": "tsu", "て": "te", "と": "to",
		"だ": "da", "ぢ": "ji", "づ": "zu", "で": "de", "ど": "do",

		"な": "na", "に": "ni", "ぬ": "nu", "ね": "ne", "の": "no",

		"は": "ha", "ひ": "hi", "ふ": "fu", "へ": "he", "ほ": "ho",
		"ば": "ba", "び": "bi", "ぶ": "bu", "べ": "be", "ぼ": "bo",
		"ぱ": "pa", "ぴ": "pi", "ぷ": "pu", "ぺ": "pe", "ぽ": "po",

		"ま": "ma", "み": "mi", "む": "mu", "め": "me", "も": "mo",

		"や": "ya", "ゃ": "ya", "ゆ": "yu", "ゅ": "yu", "よ": "yo", "ょ": "yo",

		"ら": "ra", "り": "ri", "る": "ru", "れ": "re", "ろ": "ro",

		"わ": "wa", "ゎ": "wa", "を": "wo",
		"ゔ": "vu",

		"きゃ": "kya", "きゅ": "kyu", "きょ": "kyo",
		"ぎゃ": "gya", "ぎゅ": "gyu", "ぎょ": "gyo",
		"しゃ": "sha", "しゅ": "shu", "しょ": "sho",
		"じゃ": "ja", "じゅ": "ju", "じょ": "jo",
		"ちゃ": "cha", "ちゅ": "chu", "ちょ": "cho",
		"ぢゃ": "ja", "ぢゅ": "ju", "ぢょ": "jo",
		"にゃ": "nya", "にゅ": "nyu", "にょ": "nyo",
		"ひゃ": "hya", "ひゅ": "hyu", "ひょ": "hyo",
		"びゃ": "bya", "びゅ": "byu", "びょ": "byo",
		"ぴゃ": "pya", "ぴゅ": "pyu", "ぴょ": "pyo",
		"みゃ": "mya", "みゅ": "myu", "みょ": "myo",
		"りゃ": "rya", "りゅ": "ryu", "りょ": "ryo",

		"ふぁ": "fa", "ふぃ": "fi", "ふぇ": "fe", "ふぉ": "fo", "ふゅ": "fyu",
		"てぃ": "ti", "てゅ": "tyu", "でぃ": "di", "でゅ": "dyu",
		"とぅ": "tu", "どぅ": "du",
		"うぃ": "wi", "うぇ": "we", "うぉ": "wo",
		"ゔぁ": "va", "ゔぃ": "vi", "ゔぇ": "ve", "ゔぉ": "vo", "ゔゅ": "vyu",
		"すぃ": "si", "ずぃ": "zi",
		"つぁ": "tsa", "つぃ": "tsi", "つぇ": "tse", "つぉ": "tso",
		"しぇ": "she", "じぇ": "je", "ちぇ": "che",
		"くぁ": "kwa", "くぃ": "kwi", "くぇ": "kwe", "くぉ": "kwo",
		"ぐぁ": "gwa", "ぐぃ": "gwi", "ぐぇ": "gwe", "ぐぉ": "gwo",
	}

	out := make(map[string]string, len(hiragana)*2)
	for kana, romaji := range hiragana {
		out[kana] = romaji
		if katakana, ok := kanaToKatakana(kana); ok {
			out[katakana] = romaji
		}
	}
	return out
}

// kanaToKatakana maps a hiragana string to its katakana equivalent. The
// hiragana and katakana letters share a fixed offset.
func kanaToKatakana(s string) (string, bool) {
	var b strings.Builder
	for _, r := range s {
		if r < 'ぁ' || r > 'ゖ' {
			return "", false
		}
		b.WriteRune(r + 0x60)
	}
	return b.String(), true
}
