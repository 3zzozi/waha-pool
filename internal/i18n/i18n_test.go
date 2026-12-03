package i18n

import (
	"sort"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/registry"
)

func TestEveryKeyTranslated(t *testing.T) {
	en, ar := Keys("en"), Keys("ar")
	sort.Strings(en)
	sort.Strings(ar)
	missing := map[string]bool{}
	for _, k := range en {
		missing[k] = true
	}
	for _, k := range ar {
		if !missing[k] {
			t.Errorf("ar has extra key %q", k)
		}
		delete(missing, k)
	}
	for k := range missing {
		t.Errorf("ar is missing %q", k)
	}
}

func TestGuidesExistForEveryProvider(t *testing.T) {
	for _, ty := range registry.Types() {
		for i := 1; i <= ty.Steps; i++ {
			key := "guide." + ty.Kind + "." + string(rune('0'+i))
			if T("en", key) == key || T("ar", key) == key {
				t.Errorf("missing guide step %s", key)
			}
		}
		for _, f := range ty.Fields {
			if T("en", "field."+f.Name) == "field."+f.Name {
				t.Errorf("missing label for field %s", f.Name)
			}
		}
	}
}

func TestSubstitutionAndFallback(t *testing.T) {
	if got := T("ar", "providers.quota", "1 GiB", "10 GiB"); !strings.Contains(got, "1 GiB") {
		t.Fatal(got)
	}
	if T("fr", "nav.files") != "Files" || T("en", "no.such.key") != "no.such.key" {
		t.Fatal("fallback")
	}
	if Dir("ar") != "rtl" || Dir("en") != "ltr" {
		t.Fatal("dir")
	}
}
