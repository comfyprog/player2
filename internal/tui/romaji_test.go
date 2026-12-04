package tui

import "testing"

func TestRomanizeKana(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "hiragana", in: "ひらがな", want: "hiragana"},
		{name: "katakana", in: "カタカナ", want: "katakana"},
		{name: "voiced kana", in: "がぎぐげござじずぜぞだぢづでどばびぶべぼぱぴぷぺぽ", want: "gagigugegozajizuzezodajizudedobabibubebopapipupepo"},
		{name: "digraphs", in: "きゃきゅきょしゃしゅしょちゃちゅちょじゃじゅじょ", want: "kyakyukyoshashushochachuchojajujo"},
		{name: "small vowels", in: "ふぁふぃふぇふぉしぇじぇちぇ", want: "fafifefoshejeche"},
		{name: "katakana digraphs", in: "ヴァイオリン", want: "vaiorin"},
		{name: "small tsu", in: "がっこう", want: "gakkou"},
		{name: "small tsu before ch", in: "まっちゃ", want: "matcha"},
		{name: "long vowel", in: "コーヒー", want: "koohii"},
		{name: "long vowel with digraph", in: "パーティー", want: "paatii"},
		{name: "n before vowel", in: "しんいち", want: "shin'ichi"},
		{name: "n before y", in: "しんよう", want: "shin'you"},
		{name: "n before n", in: "こんにちは", want: "konnichiha"},
		{name: "wo", in: "を", want: "wo"},
		{name: "standalone n", in: "ん", want: "n"},
		{name: "mixed kana and kanji", in: "夜に駆ける", want: "夜ni駆keru"},
		{name: "latin and punctuation untouched", in: "Track 01 (Live)", want: "Track 01 (Live)"},
		{name: "halfwidth katakana untouched", in: "ｶﾀｶﾅ", want: "ｶﾀｶﾅ"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := romanizeKana(test.in); got != test.want {
				t.Errorf("romanizeKana(%q) = %q, want %q", test.in, got, test.want)
			}
		})
	}
}
