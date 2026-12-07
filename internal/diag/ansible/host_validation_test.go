package ansible

import "testing"

func TestValidateHostAcceptsOnlySingleIPAddressOrDNSName(t *testing.T) {
	valid := []string{"10.0.0.5", "2001:db8::5", "node.example.com"}
	for _, host := range valid {
		if err := validateHost(host); err != nil {
			t.Fatalf("validateHost(%q): %v", host, err)
		}
	}

	for _, host := range []string{"web[01:03]", "web1,web2", "web:vars", "bad/name"} {
		if err := validateHost(host); err == nil {
			t.Errorf("validateHost(%q) accepted inventory expression", host)
		}
	}
}
