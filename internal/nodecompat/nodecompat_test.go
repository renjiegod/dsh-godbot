package nodecompat

import (
	"strings"
	"testing"
)

// The messages are what Node 24's util.parseArgs throws for the same input.
func TestParseArgsMatchesNode(t *testing.T) {
	web := "web"
	options := map[string]Option{"home": {String: true}, "profile": {String: true, Default: &web}, "map": {String: true, Multiple: true}, "wait": {}}
	values, positionals, err := ParseArgs([]string{"--home", "/a", "--map", "x=y", "--map=z=w", "--wait", "--", "--home"}, options, true)
	if err != nil || values.Strings["home"] != "/a" || values.Strings["profile"] != "web" || strings.Join(values.Lists["map"], ",") != "x=y,z=w" ||
		!values.Booleans["wait"] || strings.Join(positionals, ",") != "--home" {
		t.Fatalf("%+v %v %v", values, positionals, err)
	}
	for _, c := range []struct {
		args       []string
		positional bool
		want       string
	}{
		{[]string{"x"}, false, "Unexpected argument 'x'. This command does not take positional arguments"},
		{[]string{"--foo"}, false, "Unknown option '--foo'"},
		{[]string{"-x"}, false, "Unknown option '-x'"},
		{[]string{"-abc"}, true, `Unknown option '-a'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- "-a"`},
		{[]string{"--=x"}, true, `Unknown option '--=x'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- "--=x"`},
		{[]string{"--home"}, false, "Option '--home <value>' argument missing"},
		{[]string{"--map", "a", "--map"}, false, "Option '--map <value>' argument missing"},
		{[]string{"--home", "-1"}, false, "Option '--home' argument is ambiguous.\nDid you forget to specify the option argument for '--home'?\nTo specify an option argument starting with a dash use '--home=-XYZ'."},
		{[]string{"--wait=1"}, false, "Option '--wait' does not take an argument"},
	} {
		if _, _, err := ParseArgs(c.args, options, c.positional); err == nil || err.Error() != c.want {
			t.Errorf("%q: %v, want %q", c.args, err, c.want)
		}
	}
	if values, _, err := ParseArgs([]string{"--home", "-"}, options, false); err != nil || values.Strings["home"] != "-" {
		t.Fatalf("a lone dash is a value: %v %v", values, err)
	}
}
