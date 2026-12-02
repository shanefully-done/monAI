package config

import (
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	src := `
# comment
APP_ENV=production
export API_KEY="a b c"
QUOTED='single # not comment'
INLINE=value # trailing comment
EMPTY=
ESCAPED="line\nbreak"
`
	got, err := ParseDotEnv(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"APP_ENV": "production",
		"API_KEY": "a b c",
		"QUOTED":  "single # not comment",
		"INLINE":  "value",
		"EMPTY":   "",
		"ESCAPED": "line\nbreak",
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: want %q got %q", k, v, got[k])
		}
	}
}

func TestParseDotEnvRejectsMalformed(t *testing.T) {
	for _, src := range []string{"NOEQUALS", "=value", "A=\"unterminated", "A=\"x\" trailing"} {
		if _, err := ParseDotEnv(strings.NewReader(src)); err == nil {
			t.Fatalf("expected error for %q", src)
		}
	}
}
