package release

import (
	"path/filepath"
	"testing"
)

func TestMarketplacePathExpandsHome(t *testing.T) {
	home := t.TempDir()
	var err error
	home, err = filepath.Abs(home)
	if err != nil {
		t.Fatal(err)
	}
	home, err = resolvePath(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()

	for _, tc := range []struct {
		value string
		want  string
	}{
		{value: "~", want: home},
		{value: "~/a", want: filepath.Join(home, "a")},
		{value: `~\a`, want: filepath.Join(home, "a")},
	} {
		t.Run(tc.value, func(t *testing.T) {
			got, err := MarketplacePath(root, tc.value)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("MarketplacePath(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}
