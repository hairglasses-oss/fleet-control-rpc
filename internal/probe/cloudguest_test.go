package probe

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

type strictDMISource struct {
	t     *testing.T
	files map[string]string
	errs  map[string]error
}

func (s strictDMISource) ReadFile(path string) ([]byte, error) {
	if err, ok := s.errs[path]; ok {
		return nil, err
	}
	if body, ok := s.files[path]; ok {
		return []byte(body), nil
	}
	return nil, fs.ErrNotExist
}

func (s strictDMISource) Glob(pattern string) ([]string, error) {
	s.t.Fatalf("unexpected Glob call: %s", pattern)
	return nil, errors.New("glob forbidden")
}

func (s strictDMISource) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	s.t.Fatalf("unexpected subprocess Run call: %s %v", name, args)
	return nil, errors.New("exec forbidden")
}

func TestCollectCloudGuestProviders(t *testing.T) {
	cases := []struct {
		name      string
		files     map[string]string
		wantProv  string
		wantFacts map[string]string
		forbidKey []string
	}{
		{
			name: "gcp full dmi",
			files: map[string]string{
				dmiProductNamePath: "Google Compute Engine\n",
				dmiSysVendorPath:   "Google\n",
				dmiBoardVendorPath: "Google\n",
			},
			wantProv: CloudProviderGCP,
			wantFacts: map[string]string{
				FactCloudDMIProductName: "Google Compute Engine",
				FactCloudDMISysVendor:   "Google",
				FactCloudDMIBoardVendor: "Google",
			},
		},
		{
			name: "gcp product_name only",
			files: map[string]string{
				dmiProductNamePath: "Google Compute Engine\n",
			},
			wantProv: CloudProviderGCP,
			wantFacts: map[string]string{
				FactCloudDMIProductName: "Google Compute Engine",
			},
			forbidKey: []string{FactCloudDMISysVendor, FactCloudDMIBoardVendor},
		},
		{
			name: "gcp sys_vendor only",
			files: map[string]string{
				dmiSysVendorPath: "Google\n",
			},
			wantProv: CloudProviderGCP,
			wantFacts: map[string]string{
				FactCloudDMISysVendor: "Google",
			},
		},
		{
			name: "gcp board_vendor only",
			files: map[string]string{
				dmiBoardVendorPath: "Google\n",
			},
			wantProv: CloudProviderGCP,
			wantFacts: map[string]string{
				FactCloudDMIBoardVendor: "Google",
			},
		},
		{
			name: "gcp case insensitive and nul padded",
			files: map[string]string{
				dmiProductNamePath: "  google compute engine\x00\r\n",
			},
			wantProv: CloudProviderGCP,
			wantFacts: map[string]string{
				FactCloudDMIProductName: "google compute engine",
			},
		},
		{
			name: "aws nitro instance shape",
			files: map[string]string{
				dmiProductNamePath: "c6i.xlarge\n",
				dmiSysVendorPath:   "Amazon EC2\n",
				dmiBoardVendorPath: "Amazon EC2\n",
			},
			wantProv: CloudProviderAWS,
			wantFacts: map[string]string{
				FactCloudDMIProductName: "c6i.xlarge",
				FactCloudDMISysVendor:   "Amazon EC2",
				FactCloudDMIBoardVendor: "Amazon EC2",
			},
		},
		{
			name: "aws product_name only",
			files: map[string]string{
				dmiProductNamePath: "Amazon EC2\n",
			},
			wantProv: CloudProviderAWS,
			wantFacts: map[string]string{
				FactCloudDMIProductName: "Amazon EC2",
			},
		},
		{
			name: "aws board_vendor case insensitive",
			files: map[string]string{
				dmiBoardVendorPath: "amazon ec2\n",
			},
			wantProv: CloudProviderAWS,
			wantFacts: map[string]string{
				FactCloudDMIBoardVendor: "amazon ec2",
			},
		},
		{
			name: "bare metal desktop",
			files: map[string]string{
				dmiProductNamePath: "System Product Name\n",
				dmiSysVendorPath:   "ASUS\n",
				dmiBoardVendorPath: "ASUSTeK COMPUTER INC.\n",
			},
			wantProv: CloudProviderNone,
			wantFacts: map[string]string{
				FactCloudDMIProductName: "System Product Name",
				FactCloudDMISysVendor:   "ASUS",
				FactCloudDMIBoardVendor: "ASUSTeK COMPUTER INC.",
			},
		},
		{
			name: "bare metal single dmi file",
			files: map[string]string{
				dmiSysVendorPath: "LENOVO\n",
			},
			wantProv: CloudProviderNone,
			wantFacts: map[string]string{
				FactCloudDMISysVendor: "LENOVO",
			},
			forbidKey: []string{FactCloudDMIProductName, FactCloudDMIBoardVendor},
		},
		{
			name: "negative control similar google product is not gcp",
			files: map[string]string{
				dmiProductNamePath: "Google Pixelbook\n",
				dmiSysVendorPath:   "coreboot\n",
			},
			wantProv: CloudProviderNone,
		},
		{
			name: "negative control similar amazon vendor is not aws",
			files: map[string]string{
				dmiProductNamePath: "Amazon Fire\n",
				dmiSysVendorPath:   "Amazon\n",
			},
			wantProv: CloudProviderNone,
		},
		{
			name: "negative control generic qemu is none",
			files: map[string]string{
				dmiProductNamePath: "QEMU Standard PC (i440FX + PIIX, 1996)\n",
				dmiSysVendorPath:   "QEMU\n",
			},
			wantProv: CloudProviderNone,
		},
		{
			name:      "negative control unreadable empty tree is unknown never none",
			files:     nil,
			wantProv:  CloudProviderUnknown,
			forbidKey: []string{FactCloudDMIProductName, FactCloudDMISysVendor, FactCloudDMIBoardVendor},
		},
		{
			name: "negative control blank nul dmi files are unknown never none",
			files: map[string]string{
				dmiProductNamePath: "\n",
				dmiSysVendorPath:   "   \x00\r\n",
				dmiBoardVendorPath: "",
			},
			wantProv:  CloudProviderUnknown,
			forbidKey: []string{FactCloudDMIProductName, FactCloudDMISysVendor, FactCloudDMIBoardVendor},
		},
		{
			name: "negative control contradictory gcp and aws dmi is unknown",
			files: map[string]string{
				dmiProductNamePath: "Google Compute Engine\n",
				dmiSysVendorPath:   "Amazon EC2\n",
			},
			wantProv: CloudProviderUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for p, body := range tc.files {
				mustWrite(t, filepath.Join(dir, p), body)
			}
			facts := map[string]string{}
			collectCloudGuest(FixtureSource{Dir: dir}, facts)
			if got := facts[FactCloudProvider]; got != tc.wantProv {
				t.Fatalf("cloud.provider = %q, want %q (facts=%v)", got, tc.wantProv, facts)
			}
			for k, want := range tc.wantFacts {
				if got := facts[k]; got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
			for _, fk := range tc.forbidKey {
				if v, ok := facts[fk]; ok {
					t.Errorf("unexpected fact %s = %q", fk, v)
				}
			}
		})
	}
}

func TestCollectCloudGuestStrictSourceAndPermissionDenied(t *testing.T) {
	collectCloudGuest(strictDMISource{t: t}, nil)

	partialPerm := strictDMISource{
		t:     t,
		files: map[string]string{dmiProductNamePath: "c6i.xlarge\n"},
		errs:  map[string]error{dmiSysVendorPath: fs.ErrPermission},
	}
	facts := map[string]string{}
	collectCloudGuest(partialPerm, facts)
	if got := facts[FactCloudProvider]; got != CloudProviderUnknown {
		t.Fatalf("partial permission denial must be unknown, got %q (%v)", got, facts)
	}

	allPerm := strictDMISource{
		t: t,
		errs: map[string]error{
			dmiProductNamePath: fs.ErrPermission,
			dmiSysVendorPath:   fs.ErrPermission,
			dmiBoardVendorPath: fs.ErrPermission,
		},
	}
	facts = map[string]string{}
	collectCloudGuest(allPerm, facts)
	if got := facts[FactCloudProvider]; got != CloudProviderUnknown {
		t.Fatalf("all permission denial must be unknown, got %q (%v)", got, facts)
	}

	longName := strings.Repeat("X", 200)
	truncSrc := strictDMISource{
		t:     t,
		files: map[string]string{dmiProductNamePath: longName + "\nsecond-line\n"},
	}
	facts = map[string]string{}
	collectCloudGuest(truncSrc, facts)
	if got := facts[FactCloudProvider]; got != CloudProviderNone {
		t.Fatalf("expected none on long bare-metal name, got %q", got)
	}
	if len(facts[FactCloudDMIProductName]) != maxDMILen {
		t.Fatalf("product_name len = %d, want %d", len(facts[FactCloudDMIProductName]), maxDMILen)
	}

	ioErrSrc := strictDMISource{
		t:     t,
		files: map[string]string{dmiProductNamePath: "c6i.xlarge\n"},
		errs:  map[string]error{dmiSysVendorPath: errors.New("input/output error")},
	}
	facts = map[string]string{}
	collectCloudGuest(ioErrSrc, facts)
	if got := facts[FactCloudProvider]; got != CloudProviderUnknown {
		t.Fatalf("non-ENOENT I/O error must be unknown, got %q (%v)", got, facts)
	}

	gcpWithPermErr := strictDMISource{
		t:     t,
		files: map[string]string{dmiProductNamePath: "Google Compute Engine\n"},
		errs:  map[string]error{dmiSysVendorPath: fs.ErrPermission},
	}
	facts = map[string]string{}
	collectCloudGuest(gcpWithPermErr, facts)
	if got := facts[FactCloudProvider]; got != CloudProviderUnknown {
		t.Fatalf("gcp match with sys_vendor permission error must be unknown, got %q (%v)", got, facts)
	}

	gcpWithIOErr := strictDMISource{
		t:     t,
		files: map[string]string{dmiProductNamePath: "Google Compute Engine\n"},
		errs:  map[string]error{dmiSysVendorPath: errors.New("input/output error")},
	}
	facts = map[string]string{}
	collectCloudGuest(gcpWithIOErr, facts)
	if got := facts[FactCloudProvider]; got != CloudProviderUnknown {
		t.Fatalf("gcp match with sys_vendor I/O error must be unknown, got %q (%v)", got, facts)
	}

	dirInPlace := t.TempDir()
	mustWrite(t, filepath.Join(dirInPlace, dmiProductNamePath), "Google Compute Engine\n")
	if err := os.MkdirAll(filepath.Join(dirInPlace, dmiSysVendorPath), 0o755); err != nil {
		t.Fatal(err)
	}
	facts = map[string]string{}
	collectCloudGuest(FixtureSource{Dir: dirInPlace}, facts)
	if got := facts[FactCloudProvider]; got != CloudProviderUnknown {
		t.Fatalf("EISDIR on sys_vendor must be unknown, got %q (%v)", got, facts)
	}

	utf8Long := "A" + strings.Repeat("€", 43)
	utf8Src := strictDMISource{
		t:     t,
		files: map[string]string{dmiProductNamePath: utf8Long + "\n"},
	}
	facts = map[string]string{}
	collectCloudGuest(utf8Src, facts)
	gotUTF8 := facts[FactCloudDMIProductName]
	if !utf8.ValidString(gotUTF8) {
		t.Fatalf("truncated multi-byte UTF-8 product_name is invalid UTF-8: %q", gotUTF8)
	}
	if len(gotUTF8) > maxDMILen || len(gotUTF8) != 127 {
		t.Fatalf("truncated multi-byte UTF-8 product_name len = %d, want 127 (<= %d)", len(gotUTF8), maxDMILen)
	}
}

func TestCollectWiresCloudGuestFacts(t *testing.T) {
	node1 := Collect(context.Background(), FixtureSource{Dir: filepath.Join("testdata", "host-node-1-like")}, Options{Now: fixedNow, Hostname: "node-1"})
	if got := node1.Facts[FactCloudProvider]; got != CloudProviderNone {
		t.Fatalf("node-1 cloud.provider = %q, want %q", got, CloudProviderNone)
	}
	if node1.Facts[FactCloudDMIProductName] != "System Product Name" || node1.Facts[FactCloudDMISysVendor] != "ASUS" {
		t.Fatalf("node-1 dmi facts = %v", node1.Facts)
	}
	if _, ok := node1.Facts[FactCloudDMIBoardVendor]; ok {
		t.Fatalf("unexpected board_vendor on node-1 fixture: %v", node1.Facts)
	}

	empty := Collect(context.Background(), FixtureSource{Dir: t.TempDir()}, Options{Now: fixedNow, Hostname: "empty"})
	if got := empty.Facts[FactCloudProvider]; got != CloudProviderUnknown {
		t.Fatalf("empty cloud.provider = %q, want %q", got, CloudProviderUnknown)
	}

	gceDir := t.TempDir()
	mustWrite(t, filepath.Join(gceDir, dmiProductNamePath), "Google Compute Engine\n")
	mustWrite(t, filepath.Join(gceDir, dmiSysVendorPath), "Google\n")
	gce := Collect(context.Background(), FixtureSource{Dir: gceDir}, Options{Now: fixedNow, Hostname: "gce-1"})
	if got := gce.Facts[FactCloudProvider]; got != CloudProviderGCP {
		t.Fatalf("gce cloud.provider = %q, want %q", got, CloudProviderGCP)
	}
	if len(gce.Errors) != len(empty.Errors) {
		t.Fatalf("cloud guest facts changed Errors: %v vs %v", gce.Errors, empty.Errors)
	}
}
