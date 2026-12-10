package util

import "testing"

func TestFfmpegSanitizeDrawtext(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{name: "plain text is left alone", text: "plain text", want: "plain text"},
		{name: "percent signs are left to be drawn", text: "100% sure %{n}", want: "100% sure %{n}"},
		{name: "colons are escaped", text: "a:b", want: `a\:b`},
		{name: "quotes are escaped", text: "it's", want: `it\'s`},
		{name: "backslashes are escaped", text: `C:\Users`, want: `C\:\\Users`},
		{name: "backslashes are escaped before anything adds one", text: `a\:b`, want: `a\\\:b`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FfmpegSanitizeDrawtext(tt.text); got != tt.want {
				t.Errorf("FfmpegSanitizeDrawtext() = %q, want %q", got, tt.want)
			}
		})
	}
}
