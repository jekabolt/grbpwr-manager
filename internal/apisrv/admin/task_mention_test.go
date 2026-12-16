package admin

import (
	"strings"
	"testing"
)

func TestParseMentions(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"@vlad посмотри", []string{"vlad"}},
		{"ок, @Vlad и @sonya.", []string{"vlad", "sonya"}},
		{"почта vlad@grbpwr.com и путь a/@b", nil},
		{"@vlad\\_k, @vlad\\_k ещё раз", []string{"vlad_k"}},
		{"(@kolya) - [@timofei]", []string{"kolya", "timofei"}},
		{"@ одинокая", nil},
		{"line\n@yauhen-", []string{"yauhen"}},
	}
	for _, c := range cases {
		_, hits := parseMentions(c.in)
		var got []string
		for _, h := range hits {
			got = append(got, h.handle)
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("parseMentions(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestMentionExcerpt(t *testing.T) {
	text, hits := parseMentions("короткий текст\n\n@vlad   глянь")
	if got := mentionExcerpt(text, hits[0].pos); got != "короткий текст @vlad глянь" {
		t.Fatalf("excerpt = %q", got)
	}
	long := strings.Repeat("слово ", 40) + "@vlad " + strings.Repeat("хвост ", 60)
	text, hits = parseMentions(long)
	got := mentionExcerpt(text, hits[0].pos)
	if !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") || !strings.Contains(got, "@vlad") {
		t.Fatalf("long excerpt = %q", got)
	}
	if n := len([]rune(got)); n > mentionExcerptRunes+1 {
		t.Fatalf("long excerpt has %d runes", n)
	}
}
