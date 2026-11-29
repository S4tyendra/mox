package mox

import (
	"fmt"
	"slices"
	"strings"

	"github.com/mjl-/mox/dns"
	"github.com/mjl-/mox/smtp"
)

// SenderBlockMatch returns whether addr matches an entry in list. Entries are a
// domain (matching the domain and its subdomains) or a full email address.
func SenderBlockMatch(list []string, addr smtp.Address) bool {
	if addr.Domain.IsZero() || len(list) == 0 {
		return false
	}
	dom := strings.ToLower(addr.Domain.ASCII)
	full := strings.ToLower(string(addr.Localpart)) + "@" + dom
	for _, e := range list {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if strings.Contains(strings.TrimPrefix(e, "@"), "@") {
			if e == full {
				return true
			}
			continue
		}
		e = strings.Trim(strings.TrimPrefix(strings.TrimPrefix(e, "@"), "*."), ".")
		if e != "" && (dom == e || strings.HasSuffix(dom, "."+e)) {
			return true
		}
	}
	return false
}

// NormalizeSenderList validates and normalizes a list of sender block entries:
// domains become lower case ASCII names, addresses become lower case
// "localpart@domain". Duplicates and empty entries are removed.
func NormalizeSenderList(l []string) ([]string, error) {
	out := []string{}
	for _, e := range l {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		var v string
		if s := strings.TrimPrefix(e, "@"); strings.Contains(s, "@") {
			a, err := smtp.ParseAddress(s)
			if err != nil {
				return nil, fmt.Errorf("invalid address %q: %v", e, err)
			}
			v = strings.ToLower(string(a.Localpart)) + "@" + strings.ToLower(a.Domain.ASCII)
		} else {
			s = strings.Trim(strings.TrimPrefix(s, "*."), ".")
			d, err := dns.ParseDomain(s)
			if err != nil {
				return nil, fmt.Errorf("invalid domain %q: %v", e, err)
			}
			v = strings.ToLower(d.ASCII)
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}
