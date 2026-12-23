package cli

import (
	"strings"
	"testing"
)

func TestFilmsURLFromEnv(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == filmsURLEnv {
				return v
			}
			return ""
		}
	}
	for _, none := range []string{"", "  "} {
		if u, err := filmsURLFromEnv(env(none)); u != nil || err != nil {
			t.Errorf("%q: got %v, %v, want no setting", none, u, err)
		}
	}
	if u, err := filmsURLFromEnv(env(" https://films.example.org/ ")); err != nil || u.String() != "https://films.example.org" {
		t.Errorf("good address: %v, %v", u, err)
	}
	if _, err := filmsURLFromEnv(env("http://films.example.org")); err == nil || !strings.Contains(err.Error(), filmsURLEnv) {
		t.Errorf("a bad address must stop the server and name the setting: %v", err)
	}
}
