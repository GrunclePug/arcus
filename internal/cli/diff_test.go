package cli

import (
	"slices"
	"testing"
)

func TestLineDiff(t *testing.T) {
	tests := []struct {
		name, a, b string
		want       []string
	}{
		{"changed line", "keep\nversion 1\nend", "keep\nversion 2\nend", []string{"- version 1", "+ version 2"}},
		{"added", "a\nb", "a\nnew\nb", []string{"+ new"}},
		{"removed", "a\nold\nb", "a\nb", []string{"- old"}},
		{"same", "a\nb", "a\nb", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := lineDiff(tt.a, tt.b); !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSanitizeTerminal(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"plain text\twith tab", "plain text\twith tab"},
		{"Österreich Ārchus", "Österreich Ārchus"},
		{"\x1b[2J\x1b[Hfake\r\n", `\x1b[2J\x1b[Hfake\x0d\x0a`},
		{"a\x7fb\u0085c\u202ed", `a\x7fb\x85c\u202ed`},
		{"bad\xffutf8", `bad\xffutf8`},
	}
	for _, tt := range tests {
		if got := sanitizeTerminal(tt.in); got != tt.want {
			t.Errorf("sanitizeTerminal(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if got := sanitizeLines("line1\x1b[31m\nline2\r"); got != "line1\\x1b[31m\nline2\\x0d" {
		t.Errorf("sanitizeLines = %q", got)
	}
}

func TestReadDiffFileRejectsNonRegular(t *testing.T) {
	if _, _, err := readDiffFile(t.TempDir()); err == nil {
		t.Fatal("readDiffFile on directory returned nil error")
	}
}
