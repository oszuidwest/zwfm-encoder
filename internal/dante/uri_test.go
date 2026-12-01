package dante

import (
	"net/url"
	"strings"
	"testing"
)

func TestIsInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "lowercase", input: "dante://tx/left/right", want: true},
		{name: "uppercase", input: "DANTE://tx/left/right", want: true},
		{name: "other scheme", input: "https://tx/left/right", want: false},
		{name: "not a URL", input: "://", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := IsInput(test.input); got != test.want {
				t.Fatalf("IsInput(%q) = %v, want %v", test.input, got, test.want)
			}
		})
	}
}

// danteURI builds an input URI with escaped channel names.
func danteURI(transmitter, left, right string) string {
	return "dante://" + transmitter + "/" + url.PathEscape(left) + "/" + url.PathEscape(right)
}

func TestParseInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		input     string
		want      inputConfig
		wantError string // substring of the expected error; empty for success
	}{
		{
			name:  "ordinary",
			input: "dante://studio-tx/Program%20L/Program%20R",
			want: inputConfig{
				transmitter: "studio-tx",
				left:        "Program L",
				right:       "Program R",
			},
		},
		{
			name:  "encoded slash and interface",
			input: "DANTE://tx/A%2FB/C%2FD?interface=en0",
			want: inputConfig{
				transmitter: "tx",
				left:        "A/B",
				right:       "C/D",
				interfaceID: "en0",
			},
		},
		{name: "missing transmitter", input: "dante:///left/right", wantError: inputFormat},
		{name: "one channel", input: "dante://tx/left", wantError: inputFormat},
		{name: "three channels", input: "dante://tx/a/b/c", wantError: inputFormat},
		{name: "empty channel", input: "dante://tx//right", wantError: inputFormat},
		{name: "unknown query", input: "dante://tx/a/b?other=x", wantError: inputFormat},
		{name: "duplicate interface", input: "dante://tx/a/b?interface=x&interface=y", wantError: inputFormat},
		{name: "empty interface", input: "dante://tx/a/b?interface=", wantError: inputFormat},
		{name: "fragment", input: "dante://tx/a/b#fragment", wantError: inputFormat},
		{name: "wrong scheme", input: "udp://tx/a/b", wantError: inputFormat},
		{name: "bad escape", input: "dante://tx/%zz/b", wantError: inputFormat},
		// Device names are 1-31 ASCII letters, digits or hyphens without a
		// leading or trailing hyphen; channel names are 1-31 printable ASCII
		// characters except '=', '.' and '@'.
		{
			name:  "31 character names",
			input: danteURI(strings.Repeat("a", 31), strings.Repeat("L", 31), strings.Repeat("R", 31)),
			want:  inputConfig{transmitter: strings.Repeat("a", 31), left: strings.Repeat("L", 31), right: strings.Repeat("R", 31)},
		},
		{name: "single character device", input: danteURI("1", "L", "R"), want: inputConfig{transmitter: "1", left: "L", right: "R"}},
		{name: "two character device", input: danteURI("A1", "L", "R"), want: inputConfig{transmitter: "A1", left: "L", right: "R"}},
		{
			name:  "encoded punctuation",
			input: danteURI("Studio-1", "A/B ?#~", "C/D ?#~"),
			want:  inputConfig{transmitter: "Studio-1", left: "A/B ?#~", right: "C/D ?#~"},
		},
		{name: "long device", input: danteURI(strings.Repeat("a", 32), "L", "R"), wantError: "transmitter name must"},
		{name: "leading hyphen", input: danteURI("-tx", "L", "R"), wantError: "transmitter name must"},
		{name: "trailing hyphen", input: danteURI("tx-", "L", "R"), wantError: "transmitter name must"},
		{name: "unicode device", input: danteURI("日本", "L", "R"), wantError: "transmitter name must"},
		{name: "port", input: danteURI("tx:4455", "L", "R"), wantError: "transmitter name must"},
		{name: "domain", input: danteURI("tx.local", "L", "R"), wantError: "transmitter name must"},
		{name: "underscore", input: danteURI("studio_tx", "L", "R"), wantError: "transmitter name must"},
		{name: "long left", input: danteURI("tx", strings.Repeat("L", 32), "R"), wantError: "left channel:"},
		{name: "long right", input: danteURI("tx", "L", strings.Repeat("R", 32)), wantError: "right channel:"},
		{name: "unicode channel", input: danteURI("tx", "L", "日本"), wantError: "right channel:"},
		{name: "equals", input: danteURI("tx", "L=1", "R"), wantError: "left channel:"},
		{name: "dot", input: danteURI("tx", "L", "R.1"), wantError: "right channel:"},
		{name: "at", input: danteURI("tx", "L@1", "R"), wantError: "left channel:"},
		{name: "control character", input: danteURI("tx", "L\n", "R"), wantError: "left channel:"},
		{name: "nul", input: danteURI("tx", "L", "R\x00"), wantError: "right channel:"},
		{name: "delete", input: danteURI("tx", "L\x7f", "R"), wantError: "left channel:"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseInput(test.input)
			if test.wantError != "" {
				if err == nil {
					t.Fatalf("parseInput(%q) unexpectedly succeeded: %#v", test.input, got)
				}
				if !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("parseInput(%q) error = %v, want %s", test.input, err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseInput(%q): %v", test.input, err)
			}
			if got != test.want {
				t.Fatalf("parseInput(%q) = %#v, want %#v", test.input, got, test.want)
			}
		})
	}
}
