package main

import "testing"

func TestFitWidth(t *testing.T) {
	const line = "⠋ Loading…" // 10 runes
	tests := []struct {
		name  string
		line  string
		width int
		want  string
	}{
		{"unknown width", line, 0, line},
		{"fits", line, 80, line},
		{"one spare column", line, 11, line},
		{"exact width would wrap", line, 10, "⠋ Loadin…"},
		{"clipped rune-safe", "⠋ Loading active", 8, "⠋ Load…"},
		{"too narrow", "abc", 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fitWidth(tt.line, tt.width); got != tt.want {
				t.Errorf("fitWidth(%q, %d) = %q, want %q", tt.line, tt.width, got, tt.want)
			}
		})
	}
}
