package preprocess

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateDoesNotSplitUTF8(t *testing.T) {
	got := truncate(strings.Repeat("a", 199)+"€€", 200)
	if !utf8.ValidString(got) || len(got) > 200 {
		t.Fatalf("bad truncation: len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	if truncate("short", 200) != "short" {
		t.Fatal("short string changed")
	}
}
