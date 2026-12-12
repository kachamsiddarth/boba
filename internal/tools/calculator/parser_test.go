package calculator

import (
	"strings"
	"testing"
)

func TestArithmetic(t *testing.T) {
	for input, want := range map[string]string{
		"25 + 75": "100", "5-8": "-3", "245*89": "21805", "3/8": "0.375",
		"2+3*4": "14", "(25+75)*2": "200", "-(2+-3)": "1", ".1+0.2": "0.3",
		"1/3":                    "1/3 (approximately 0.333333333333333333)",
		"99999999999999999999+1": "100000000000000000000",
	} {
		got, err := evaluate(input)
		if err != nil || format(got) != want {
			t.Errorf("evaluate(%q) = %v, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"", "1/0", "NaN", "Inf", "2^8", "2**8", "1e3", "1 2", "1..2", "1\x00", "(2", ".", strings.Repeat("1", 1025), strings.Repeat("-", 32) + "1"} {
		if _, err := evaluate(input); err == nil {
			t.Errorf("accepted invalid expression %q", input)
		}
	}
}
