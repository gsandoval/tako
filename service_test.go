package tako

import "testing"

// The declared domain reads back, which is the whole of FL7: an app
// building an absolute URL should not have to repeat the string the
// analyzer already reads from this literal.
func TestDeclaredDomainReadsBack(t *testing.T) {
	web := Service(ServiceConfig{Domain: "example.com"})
	if got := web.Domain(); got != "example.com" {
		t.Errorf("Domain() = %q, want %q", got, "example.com")
	}
}

// A service that declared no domain reads back empty rather than
// inventing a run.app URL or a localhost: the value is what the source
// says, in every environment, or nothing.
func TestUndeclaredDomainIsEmpty(t *testing.T) {
	for name, svc := range map[string]*ServiceHandle{
		"no config":     Service(),
		"no domain set": Service(ServiceConfig{Profile: ProfileLatency}),
	} {
		if got := svc.Domain(); got != "" {
			t.Errorf("%s: Domain() = %q, want empty", name, got)
		}
		if got := svc.Domains(); len(got) != 0 {
			t.Errorf("%s: Domains() = %v, want empty", name, got)
		}
	}
}

func TestDeclaredDomainsReadsBack(t *testing.T) {
	cases := []struct {
		name string
		svc  *ServiceHandle
		want []string
	}{
		{
			name: "Domain only",
			svc:  Service(ServiceConfig{Domain: "a.example.com"}),
			want: []string{"a.example.com"},
		},
		{
			name: "Domains only",
			svc:  Service(ServiceConfig{Domains: []string{"b.example.com", "c.example.com"}}),
			want: []string{"b.example.com", "c.example.com"},
		},
		{
			name: "Domain and Domains deduplicated in order",
			svc: Service(ServiceConfig{
				Domain:  "a.example.com",
				Domains: []string{"b.example.com", "a.example.com", "", "c.example.com"},
			}),
			want: []string{"a.example.com", "b.example.com", "c.example.com"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.svc.Domains()
			if len(got) != len(tc.want) {
				t.Fatalf("Domains() = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("Domains()[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
			if tc.svc.Domain() != tc.want[0] {
				t.Errorf("Domain() = %q, want %q", tc.svc.Domain(), tc.want[0])
			}
			// Mutating returned slice must not mutate handle state.
			got[0] = "mutated.example.com"
			if second := tc.svc.Domains(); second[0] != tc.want[0] {
				t.Errorf("returned slice aliases internal state: %v", second)
			}
		})
	}
}
