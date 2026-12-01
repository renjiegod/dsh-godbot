package jsvalue

import (
	"math"
	"testing"
)

// The expected texts are what Node 24 prints for the same values.
func TestFormatNumberMatchesJavaScript(t *testing.T) {
	tenth := 0.1 // not folded to 0.3 at compile time
	for _, c := range []struct {
		in   float64
		want string
	}{
		{0, "0"}, {math.Copysign(0, -1), "0"}, {1, "1"}, {-1, "-1"}, {0.1, "0.1"}, {1.5, "1.5"},
		{123456789, "123456789"}, {1e20, "100000000000000000000"}, {1e21, "1e+21"}, {1.2e21, "1.2e+21"},
		{123456789012345680000, "123456789012345680000"}, {1e-6, "0.000001"}, {1e-7, "1e-7"}, {1.5e-7, "1.5e-7"},
		{0.000001234, "0.000001234"}, {5e-324, "5e-324"}, {1.7976931348623157e308, "1.7976931348623157e+308"},
		{1 << 53, "9007199254740992"}, {1<<53 + 2, "9007199254740994"}, {-1234.5678, "-1234.5678"}, {100, "100"},
		{1e100, "1e+100"}, {tenth + 0.2, "0.30000000000000004"}, {1.0 / 3, "0.3333333333333333"},
		{12345678901234567890, "12345678901234567000"},
	} {
		if got := FormatNumber(c.in); got != c.want {
			t.Errorf("FormatNumber(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestStringNumberMatchesJavaScript(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"1", "1"}, {"  12  ", "12"}, {"0x1F", "31"}, {"0b101", "5"}, {"0o17", "15"}, {"1e3", "1000"}, {".5", "0.5"},
		{"5.", "5"}, {"+3", "3"}, {"-3", "-3"}, {"Infinity", "Infinity"}, {"-Infinity", "-Infinity"}, {"abc", "NaN"},
		{"", "0"}, {"  ", "0"}, {"1e", "NaN"}, {"0x", "NaN"}, {"1_0", "NaN"}, {"12px", "NaN"}, {"\u00a03\u00a0", "3"},
		{"-0x10", "NaN"}, {"0X1f", "31"},
	} {
		if got := FormatNumber(StringNumber(c.in)); got != c.want {
			t.Errorf("Number(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestObjectOrderAndStringEscapes(t *testing.T) {
	v, err := Parse([]byte(`{"b":1,"2":2,"1":3,"01":4,"4294967295":5,"4294967294":6,"a":7}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(Stringify(v)), `{"1":3,"2":2,"4294967294":6,"b":1,"01":4,"4294967295":5,"a":7}`; got != want {
		t.Fatalf("order %s, want %s", got, want)
	}
	s := "a\u2028b\u0001\u007f\"\\\n\t\b\f\r"
	if got, want := string(Stringify(s)), "\"a\u2028b\\u0001\u007f\\\"\\\\\\n\\t\\b\\f\\r\""; got != want {
		t.Fatalf("escapes %s, want %s", got, want)
	}
	dup, _ := Parse([]byte(`{"a":1,"b":2,"a":3}`))
	if got := string(Stringify(dup)); got != `{"a":3,"b":2}` {
		t.Fatalf("duplicate keys %s", got)
	}
	nested, _ := Parse([]byte(` {"x":[1,{"y":[]},{}],"z":1.0} `))
	if got, want := string(Indent(nested, "  ")), "{\n  \"x\": [\n    1,\n    {\n      \"y\": []\n    },\n    {}\n  ],\n  \"z\": 1\n}"; got != want {
		t.Fatalf("indent\n%s\nwant\n%s", got, want)
	}
}

func TestParseErrors(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", "Unexpected end of JSON input"},
		{"   ", "Unexpected end of JSON input"},
		{`{"a":`, "Unexpected end of JSON input"},
		{"Not Found", `Unexpected token 'N', "Not Found" is not valid JSON`},
		{"<!DOCTYPE html>", `Unexpected token '<', "<!DOCTYPE html>" is not valid JSON`},
		{"<html><body>Bad gateway</body></html>", `Unexpected token '<', "<html><bod"... is not valid JSON`},
	} {
		_, err := Parse([]byte(c.in))
		if err == nil || err.Error() != c.want {
			t.Errorf("Parse(%q) = %v, want %q", c.in, err, c.want)
		}
	}
	if _, err := Parse([]byte(`{} x`)); err == nil {
		t.Fatal("trailing data parsed")
	}
}
