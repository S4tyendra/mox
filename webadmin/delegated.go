package webadmin

// Delegated (domain) admins. The super admin (empty username, admin password
// file) can call all methods. Delegated admins can only call the methods in
// delegatedAllowed and those starting with "T2". T2 methods only operate on
// domains assigned to the admin, and accounts created by the admin.

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mjl-/bstore"
	"github.com/mjl-/sherpa"

	"github.com/mjl-/mox/admin"
	"github.com/mjl-/mox/config"
	"github.com/mjl-/mox/dns"
	mox "github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/smtp"
	"github.com/mjl-/mox/smtplive"
	"github.com/mjl-/mox/store"
	"github.com/mjl-/mox/webauth"
	"github.com/mjl-/mox/webauthn"
)

// API methods a delegated admin may call, in addition to all "T2*" methods.
var delegatedAllowed = map[string]bool{
	"LoginPrep": true,
	"Login":     true,
	"LoginUser": true,
	"Logout":    true,
	"Version":   true,
	"Self":      true,
}

// Methods that can be called without session.
var noSessionMethods = map[string]bool{
	"LoginPrep":               true,
	"Login":                   true,
	"LoginUser":               true,
	"AdminPasskeyLoginBegin":  true,
	"AdminPasskeyLoginFinish": true,
}

func delegatedMayCall(method string) bool {
	return delegatedAllowed[method] || strings.HasPrefix(method, "T2")
}

func reqInfo(ctx context.Context) requestInfo {
	return ctx.Value(requestInfoCtxKey).(requestInfo)
}

func xsuper(ctx context.Context) {
	if reqInfo(ctx).AdminName != "" {
		panic(&sherpa.Error{Code: "user:error", Message: "only the super admin can do this"})
	}
}

// xdelegated returns the current delegated admin, failing for the super admin.
func xdelegated(ctx context.Context) store.AdminUser {
	name := reqInfo(ctx).AdminName
	if name == "" {
		panic(&sherpa.Error{Code: "user:error", Message: "only for delegated admins, the super admin uses the main admin pages"})
	}
	u, err := store.AdminUserGet(ctx, name)
	if err != nil || u.Disabled {
		panic(&sherpa.Error{Code: "user:noAuth", Message: "admin removed or disabled"})
	}
	return u
}

func audit(ctx context.Context, action, format string, args ...any) {
	err := store.AdminAuditAdd(ctx, reqInfo(ctx).AdminName, action, fmt.Sprintf(format, args...))
	pkglog.WithContext(ctx).Check(err, "adding admin audit entry")
}

// LoginUser logs in a super admin (empty username) or delegated admin.
func (w Admin) LoginUser(ctx context.Context, loginToken, username, password string) store.CSRFToken {
	log := pkglog.WithContext(ctx)
	ri := reqInfo(ctx)
	csrfToken, err := webauth.Login(ctx, log, webauth.Admin, "webadmin", w.cookiePath, w.isForwarded, ri.Response, ri.Request, loginToken, strings.ToLower(strings.TrimSpace(username)), password)
	if _, ok := err.(*sherpa.Error); ok {
		panic(err)
	}
	xcheckf(ctx, err, "login")
	return csrfToken
}

// AdminSelf describes the logged in admin.
type AdminSelf struct {
	Name    string // Empty for super admin.
	Super   bool
	Domains []string
}

// Self returns information about the logged in admin.
func (Admin) Self(ctx context.Context) AdminSelf {
	name := reqInfo(ctx).AdminName
	if name == "" {
		return AdminSelf{Super: true, Domains: []string{}}
	}
	u := xdelegated(ctx)
	return AdminSelf{Name: u.Name, Domains: liveDomains(u)}
}

// liveDomains returns the assigned domains that are still configured.
func liveDomains(u store.AdminUser) []string {
	l := []string{}
	for _, d := range u.Domains {
		if dd, err := dns.ParseDomain(d); err == nil {
			if _, ok := mox.Conf.Domain(dd); ok {
				l = append(l, d)
			}
		}
	}
	return l
}

// Super admin management of delegated admins.

// AdminUserInfo is a delegated admin as shown to the super admin.
type AdminUserInfo struct {
	Name     string
	Domains  []string
	Disabled bool
	Created  time.Time
	Accounts []string // Created by this admin.
	Passkeys int
}

// AdminUsers returns all delegated admins.
func (Admin) AdminUsers(ctx context.Context) []AdminUserInfo {
	xsuper(ctx)
	l, err := store.AdminUserList(ctx)
	xcheckf(ctx, err, "listing admins")
	r := []AdminUserInfo{}
	for _, u := range l {
		accs, err := store.AdminOwnedAccounts(ctx, u.Name)
		xcheckf(ctx, err, "listing accounts of admin")
		pks, err := store.WebAuthnCredentialList(ctx, store.AdminPasskeyPrefix+u.Name)
		xcheckf(ctx, err, "listing passkeys")
		if accs == nil {
			accs = []string{}
		}
		r = append(r, AdminUserInfo{u.Name, u.Domains, u.Disabled, u.Created, accs, len(pks)})
	}
	return r
}

func xcheckDomains(ctx context.Context, domains []string) []string {
	r := []string{}
	for _, d := range domains {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		dd, err := dns.ParseDomain(d)
		xcheckuserf(ctx, err, "parsing domain %q", d)
		if _, ok := mox.Conf.Domain(dd); !ok {
			xusererrorf(ctx, "domain %q not configured", d)
		}
		r = append(r, dd.Name())
	}
	return r
}

// AdminUserAdd adds a delegated admin with password, managing domains.
func (Admin) AdminUserAdd(ctx context.Context, name, password string, domains []string) {
	xsuper(ctx)
	domains = xcheckDomains(ctx, domains)
	err := store.AdminUserAdd(ctx, name, password, domains)
	xcheckuserf(ctx, err, "adding admin")
	audit(ctx, "admin.add", "%s domains=%s", name, strings.Join(domains, ","))
}

// AdminUserUpdate sets the domains and disabled state of a delegated admin.
func (Admin) AdminUserUpdate(ctx context.Context, name string, domains []string, disabled bool) {
	xsuper(ctx)
	domains = xcheckDomains(ctx, domains)
	err := store.AdminUserUpdate(ctx, name, domains, disabled)
	xcheckuserf(ctx, err, "updating admin")
	audit(ctx, "admin.update", "%s domains=%s disabled=%v", name, strings.Join(domains, ","), disabled)
}

// AdminUserSetPassword sets a new password for a delegated admin.
func (Admin) AdminUserSetPassword(ctx context.Context, name, password string) {
	xsuper(ctx)
	err := store.AdminUserSetPassword(ctx, name, password)
	xcheckuserf(ctx, err, "setting password")
	audit(ctx, "admin.password", "%s", name)
}

// AdminUserRemove removes a delegated admin. Its accounts are kept and become
// managed by the super admin only.
func (Admin) AdminUserRemove(ctx context.Context, name string) {
	xsuper(ctx)
	err := store.AdminUserRemove(ctx, name)
	xcheckuserf(ctx, err, "removing admin")
	audit(ctx, "admin.remove", "%s", name)
}

// AccountOwners returns account name to delegated admin name, for accounts
// created by delegated admins.
func (Admin) AccountOwners(ctx context.Context) map[string]string {
	xsuper(ctx)
	m, err := store.AdminAccountOwners(ctx)
	xcheckf(ctx, err, "listing account owners")
	return m
}

// AccountOwnerSet assigns an account to a delegated admin, or to the super
// admin with an empty admin name.
func (Admin) AccountOwnerSet(ctx context.Context, account, adminName string) {
	xsuper(ctx)
	if _, ok := mox.Conf.Account(account); !ok {
		xusererrorf(ctx, "no such account")
	}
	if adminName != "" {
		_, err := store.AdminUserGet(ctx, adminName)
		xcheckuserf(ctx, err, "looking up admin")
	}
	err := store.AdminAccountOwnerSet(ctx, account, adminName)
	xcheckf(ctx, err, "setting account owner")
	audit(ctx, "account.owner", "%s owner=%s", account, adminName)
}

// AdminAudit returns recent admin audit log entries.
func (Admin) AdminAudit(ctx context.Context, limit int) []store.AdminAudit {
	xsuper(ctx)
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	l, err := store.AdminAuditList(ctx, "", limit)
	xcheckf(ctx, err, "listing audit log")
	return l
}

// AccountRejectSendersSave sets the blocked senders (domains or addresses) for
// an account.
func (Admin) AccountRejectSendersSave(ctx context.Context, account string, senders []string) {
	xsuper(ctx)
	l, err := mox.NormalizeSenderList(senders)
	xcheckuserf(ctx, err, "blocked senders")
	err = admin.AccountSave(ctx, account, func(acc *config.Account) {
		acc.RejectSenders = l
		acc.RejectSenderDomains = nil
	})
	xcheckf(ctx, err, "saving blocked senders")
	audit(ctx, "account.blocklist", "%s %s", account, strings.Join(l, ","))
}

// DomainRejectSendersSave sets the blocked senders for all addresses of a domain.
func (Admin) DomainRejectSendersSave(ctx context.Context, domain string, senders []string) {
	xsuper(ctx)
	xdomainRejectSendersSave(ctx, domain, senders)
}

func xdomainRejectSendersSave(ctx context.Context, domain string, senders []string) {
	l, err := mox.NormalizeSenderList(senders)
	xcheckuserf(ctx, err, "blocked senders")
	d, err := dns.ParseDomain(domain)
	xcheckuserf(ctx, err, "parsing domain")
	err = admin.DomainSave(ctx, d.Name(), func(dc *config.Domain) error {
		dc.RejectSenders = l
		return nil
	})
	xcheckf(ctx, err, "saving blocked senders")
	audit(ctx, "domain.blocklist", "%s %s", d.Name(), strings.Join(l, ","))
}

// Delegated admin API. All methods start with T2.

// T2Domain is a domain managed by a delegated admin.
type T2Domain struct {
	Name          string // ASCII.
	Unicode       string
	Description   string
	Disabled      bool
	RejectSenders []string
	ClientHost    string // Hostname for IMAP/SMTP client settings.
}

// T2Domains returns the domains of the logged in delegated admin.
func (Admin) T2Domains(ctx context.Context) []T2Domain {
	u := xdelegated(ctx)
	r := []T2Domain{}
	for _, name := range liveDomains(u) {
		d, _ := dns.ParseDomain(name)
		dc, _ := mox.Conf.Domain(d)
		host := dc.ClientSettingsDomain
		if host == "" {
			host = mox.Conf.Static.HostnameDomain.Name()
		}
		rs := dc.RejectSenders
		if rs == nil {
			rs = []string{}
		}
		r = append(r, T2Domain{d.Name(), d.Unicode, dc.Description, dc.Disabled, rs, host})
	}
	return r
}

// T2Account is an account created by the delegated admin.
type T2Account struct {
	Name          string
	Addresses     []string
	LoginDisabled string
	RejectSenders []string
	DiskUsage     int64
	Quota         int64
}

func xowned(ctx context.Context, u store.AdminUser, account string) config.Account {
	owner, err := store.AdminAccountOwnerGet(ctx, account)
	xcheckf(ctx, err, "looking up account owner")
	acc, ok := mox.Conf.Account(account)
	if !ok || owner != u.Name {
		xusererrorf(ctx, "no such account, or not created by you")
	}
	return acc
}

func t2Account(ctx context.Context, name string, acc config.Account, withUsage bool) T2Account {
	addrs := slices.Sorted(maps.Keys(acc.Destinations))
	rs := slices.Concat(acc.RejectSenderDomains, acc.RejectSenders)
	if rs == nil {
		rs = []string{}
	}
	a := T2Account{Name: name, Addresses: addrs, LoginDisabled: acc.LoginDisabled, RejectSenders: rs, Quota: acc.QuotaMessageSize}
	if withUsage {
		log := pkglog.WithContext(ctx)
		if sa, err := store.OpenAccount(log, name, false); err == nil {
			sa.DB.Read(ctx, func(tx *bstore.Tx) error {
				du := store.DiskUsage{ID: 1}
				if err := tx.Get(&du); err == nil {
					a.DiskUsage = du.MessageSize
				}
				return nil
			})
			err := sa.Close()
			log.Check(err, "closing account")
		}
	}
	return a
}

// T2Accounts returns the accounts created by the logged in delegated admin.
func (Admin) T2Accounts(ctx context.Context) []T2Account {
	u := xdelegated(ctx)
	names, err := store.AdminOwnedAccounts(ctx, u.Name)
	xcheckf(ctx, err, "listing accounts")
	r := []T2Account{}
	for _, n := range names {
		if acc, ok := mox.Conf.Account(n); ok {
			r = append(r, t2Account(ctx, n, acc, true))
		}
	}
	return r
}

// T2Account returns a single account created by the delegated admin.
func (Admin) T2Account(ctx context.Context, account string) T2Account {
	u := xdelegated(ctx)
	acc := xowned(ctx, u, account)
	return t2Account(ctx, account, acc, true)
}

var accountNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// xaddressDomain checks that address ("localpart@domain" or "@domain" for
// catchall) is in a domain of the admin, returning the normalized address.
func xaddressDomain(ctx context.Context, u store.AdminUser, address string) string {
	address = strings.TrimSpace(address)
	var d dns.Domain
	var norm string
	if strings.HasPrefix(address, "@") {
		dd, err := dns.ParseDomain(address[1:])
		xcheckuserf(ctx, err, "parsing domain")
		d = dd
		norm = "@" + dd.Name()
	} else {
		a, err := smtp.ParseAddress(address)
		xcheckuserf(ctx, err, "parsing address")
		d = a.Domain
		norm = a.String()
	}
	if !slices.Contains(liveDomains(u), d.Name()) {
		xusererrorf(ctx, "domain %s is not managed by you", d.Name())
	}
	return norm
}

func xpassword(ctx context.Context, pw string) {
	if len(pw) < 8 {
		xusererrorf(ctx, "password must be at least 8 characters")
	}
}

func setAccountPassword(ctx context.Context, account, password string) {
	log := pkglog.WithContext(ctx)
	acc, err := store.OpenAccount(log, account, false)
	xcheckf(ctx, err, "open account")
	defer func() {
		err := acc.Close()
		log.Check(err, "closing account")
	}()
	err = acc.SetPassword(log, password)
	xcheckf(ctx, err, "setting password")
}

// T2AccountAdd creates a new account (user mailbox) with an initial address in
// one of the admin's domains, and a password.
func (Admin) T2AccountAdd(ctx context.Context, account, address, password string) T2Account {
	u := xdelegated(ctx)
	account = strings.ToLower(strings.TrimSpace(account))
	if !accountNameRegexp.MatchString(account) {
		xusererrorf(ctx, "account name must be 1-64 characters of a-z, 0-9, '.', '_', '-', starting with letter or digit")
	}
	if strings.HasPrefix(strings.TrimSpace(address), "@") {
		xusererrorf(ctx, "first address must be a full address, not a catchall")
	}
	addr := xaddressDomain(ctx, u, address)
	xpassword(ctx, password)
	if owner, err := store.AdminAccountOwnerGet(ctx, account); err == nil && owner != "" {
		// Stale owner record, e.g. account removed by super admin.
		if _, ok := mox.Conf.Account(account); !ok {
			err := store.AdminAccountOwnerRemove(ctx, account)
			xcheckf(ctx, err, "removing stale owner")
		}
	}
	err := admin.AccountAdd(ctx, account, addr)
	xcheckf(ctx, err, "adding account")
	err = store.AdminAccountOwnerSet(ctx, account, u.Name)
	xcheckf(ctx, err, "recording account owner")
	setAccountPassword(ctx, account, password)
	audit(ctx, "account.add", "%s %s", account, addr)
	acc, _ := mox.Conf.Account(account)
	return t2Account(ctx, account, acc, false)
}

// T2AddressAdd adds an address (or "@domain" catchall) in one of the admin's
// domains to an account created by the admin.
func (Admin) T2AddressAdd(ctx context.Context, account, address string) {
	u := xdelegated(ctx)
	xowned(ctx, u, account)
	addr := xaddressDomain(ctx, u, address)
	err := admin.AddressAdd(ctx, addr, account)
	xcheckf(ctx, err, "adding address")
	audit(ctx, "address.add", "%s %s", account, addr)
}

// T2AddressRemove removes an address from an account created by the admin. The
// last address cannot be removed.
func (Admin) T2AddressRemove(ctx context.Context, account, address string) {
	u := xdelegated(ctx)
	acc := xowned(ctx, u, account)
	if _, ok := acc.Destinations[address]; !ok {
		xusererrorf(ctx, "address not part of account")
	}
	xaddressDomain(ctx, u, address)
	if len(acc.Destinations) <= 1 {
		xusererrorf(ctx, "cannot remove the last address of an account")
	}
	err := admin.AddressRemove(ctx, address)
	xcheckf(ctx, err, "removing address")
	audit(ctx, "address.remove", "%s %s", account, address)
}

// T2SetPassword sets the password of an account created by the admin.
func (Admin) T2SetPassword(ctx context.Context, account, password string) {
	u := xdelegated(ctx)
	xowned(ctx, u, account)
	xpassword(ctx, password)
	setAccountPassword(ctx, account, password)
	audit(ctx, "account.password", "%s", account)
}

// T2AccountLoginDisabledSave disables login (non-empty message) or enables it
// (empty message) for an account created by the admin.
func (Admin) T2AccountLoginDisabledSave(ctx context.Context, account, loginDisabled string) {
	u := xdelegated(ctx)
	xowned(ctx, u, account)
	log := pkglog.WithContext(ctx)
	err := admin.AccountSave(ctx, account, func(acc *config.Account) {
		acc.LoginDisabled = strings.TrimSpace(loginDisabled)
	})
	xcheckf(ctx, err, "saving")
	if strings.TrimSpace(loginDisabled) != "" {
		if acc, err := store.OpenAccount(log, account, false); err == nil {
			err := acc.SessionsClear(ctx, log)
			log.Check(err, "clearing sessions")
			err = acc.Close()
			log.Check(err, "closing account")
		}
	}
	audit(ctx, "account.logindisabled", "%s %q", account, loginDisabled)
}

// T2AccountRejectSendersSave sets blocked senders for an account created by the
// admin.
func (Admin) T2AccountRejectSendersSave(ctx context.Context, account string, senders []string) {
	u := xdelegated(ctx)
	xowned(ctx, u, account)
	l, err := mox.NormalizeSenderList(senders)
	xcheckuserf(ctx, err, "blocked senders")
	err = admin.AccountSave(ctx, account, func(acc *config.Account) {
		acc.RejectSenders = l
		acc.RejectSenderDomains = nil
	})
	xcheckf(ctx, err, "saving blocked senders")
	audit(ctx, "account.blocklist", "%s %s", account, strings.Join(l, ","))
}

// T2DomainRejectSendersSave sets blocked senders for all addresses in one of the
// admin's domains.
func (Admin) T2DomainRejectSendersSave(ctx context.Context, domain string, senders []string) {
	u := xdelegated(ctx)
	d, err := dns.ParseDomain(domain)
	xcheckuserf(ctx, err, "parsing domain")
	if !slices.Contains(liveDomains(u), d.Name()) {
		xusererrorf(ctx, "domain not managed by you")
	}
	xdomainRejectSendersSave(ctx, d.Name(), senders)
}

// T2PasswordChange changes the password of the logged in delegated admin.
func (Admin) T2PasswordChange(ctx context.Context, current, password string) {
	u := xdelegated(ctx)
	if _, err := store.AdminUserVerify(ctx, u.Name, current); err != nil {
		xusererrorf(ctx, "current password is not correct")
	}
	err := store.AdminUserSetPassword(ctx, u.Name, password)
	xcheckuserf(ctx, err, "setting password")
	audit(ctx, "self.password", "")
}

// T2Audit returns the recent audit log of the delegated admin.
func (Admin) T2Audit(ctx context.Context) []store.AdminAudit {
	u := xdelegated(ctx)
	l, err := store.AdminAuditList(ctx, u.Name, 200)
	xcheckf(ctx, err, "listing audit log")
	return l
}

// Passkeys for delegated admins.

// AdminPasskey is a passkey of a delegated admin.
type AdminPasskey struct {
	CredentialID string
	Name         string
	Created      string
	LastUsed     string
}

// AdminPasskeyBegin holds the WebAuthn options for the browser.
type AdminPasskeyBegin struct {
	ChallengeID string
	Options     map[string]any
}

func (w Admin) origin(ctx context.Context) (origin, rpid string) {
	r := reqInfo(ctx).Request
	host := r.Host
	hostname := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	scheme := "http"
	if w.isForwarded && r.Header.Get("X-Forwarded-Proto") == "https" || !w.isForwarded && r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host, hostname
}

// AdminPasskeyLoginBegin starts a passkey login for a delegated admin.
func (w Admin) AdminPasskeyLoginBegin(ctx context.Context) AdminPasskeyBegin {
	ri := reqInfo(ctx)
	id, raw, err := webauthn.NewChallenge()
	xcheckf(ctx, err, "challenge")
	var tok [8]byte
	cryptorand.Read(tok[:])
	loginToken := base64.RawURLEncoding.EncodeToString(tok[:])
	webauth.LoginPrepAge(ctx, pkglog, "webadmin", w.cookiePath, w.isForwarded, ri.Response, ri.Request, loginToken, 120)
	_, rpid := w.origin(ctx)
	return AdminPasskeyBegin{
		ChallengeID: id + " " + loginToken,
		Options: map[string]any{
			"challenge":        base64.RawURLEncoding.EncodeToString(raw),
			"timeout":          120000,
			"rpId":             rpid,
			"userVerification": "required",
		},
	}
}

// AdminPasskeyLoginFinish verifies the passkey and creates a session.
func (w Admin) AdminPasskeyLoginFinish(ctx context.Context, challengeID, credentialJSON string) store.CSRFToken {
	ri := reqInfo(ctx)
	fail := func(err error) {
		if err != nil {
			pkglog.WithContext(ctx).Infox("admin passkey login", err)
		}
		panic(&sherpa.Error{Code: "user:loginFailed", Message: "passkey verification failed"})
	}
	id, loginToken, _ := strings.Cut(challengeID, " ")
	cred, err := webauthn.ParseCredential(credentialJSON)
	if err != nil {
		fail(err)
	}
	cid := cred.ID
	if cid == "" {
		cid = cred.RawID
	}
	stored, err := store.WebAuthnCredentialGet(ctx, cid)
	if err != nil || !strings.HasPrefix(stored.Account, store.AdminPasskeyPrefix) {
		panic(&sherpa.Error{Code: "user:loginFailed", Message: "unknown passkey"})
	}
	origin, rpid := w.origin(ctx)
	count, userHandle, _, err := webauthn.FinishLogin(id, credentialJSON, origin, rpid, stored.COSEKey, stored.Alg, stored.SignCount)
	if err != nil {
		fail(err)
	}
	if err := webauthn.VerifyUserHandle(stored.UserHandle, userHandle); err != nil {
		fail(err)
	}
	stored.SignCount = count
	stored.LastUsed = time.Now()
	_ = store.WebAuthnCredentialUpdate(ctx, &stored)
	name := strings.TrimPrefix(stored.Account, store.AdminPasskeyPrefix)
	csrf, err := webauth.AdminLoginVerified(ctx, pkglog, w.cookiePath, w.isForwarded, ri.Response, ri.Request, loginToken, name, "webauthn")
	if e, ok := err.(*sherpa.Error); ok {
		panic(e)
	}
	xcheckf(ctx, err, "passkey login")
	return csrf
}

// T2PasskeyRegisterBegin starts registering a passkey for the delegated admin.
func (w Admin) T2PasskeyRegisterBegin(ctx context.Context, name string) AdminPasskeyBegin {
	u := xdelegated(ctx)
	id, raw, err := webauthn.NewChallenge()
	xcheckf(ctx, err, "challenge")
	wu, err := store.WebAuthnUserEnsure(ctx, store.AdminPasskeyPrefix+u.Name, u.Name, "")
	xcheckf(ctx, err, "user handle")
	webauthn.BindUser(id, []byte(wu.Handle), store.AdminPasskeyPrefix+u.Name)
	_, rpid := w.origin(ctx)
	return AdminPasskeyBegin{
		ChallengeID: id,
		Options: map[string]any{
			"rp":               map[string]any{"name": "mox admin", "id": rpid},
			"user":             map[string]any{"id": wu.Handle, "name": u.Name + " (admin)", "displayName": u.Name + " (admin)"},
			"challenge":        base64.RawURLEncoding.EncodeToString(raw),
			"pubKeyCredParams": []map[string]any{{"type": "public-key", "alg": -7}, {"type": "public-key", "alg": -257}},
			"timeout":          120000,
			"attestation":      "none",
			"authenticatorSelection": map[string]any{
				"residentKey":      "required",
				"userVerification": "required",
			},
		},
	}
}

// T2PasskeyRegisterFinish stores the new passkey.
func (w Admin) T2PasskeyRegisterFinish(ctx context.Context, name, challengeID, credentialJSON string) AdminPasskey {
	u := xdelegated(ctx)
	if strings.TrimSpace(name) == "" {
		name = "Passkey"
	}
	origin, rpid := w.origin(ctx)
	reg, err := webauthn.FinishRegistration(challengeID, credentialJSON, origin, rpid)
	xcheckuserf(ctx, err, "register passkey")
	key := store.AdminPasskeyPrefix + u.Name
	wu, err := store.WebAuthnUserEnsure(ctx, key, u.Name, "")
	xcheckf(ctx, err, "user handle")
	c := store.WebAuthnCredential{
		CredentialID: base64.RawURLEncoding.EncodeToString(reg.CredentialID),
		UserHandle:   wu.Handle,
		Account:      key,
		LoginAddress: u.Name,
		Name:         name,
		COSEKey:      reg.COSEKey,
		Alg:          reg.Alg,
		SignCount:    reg.SignCount,
	}
	xcheckf(ctx, store.WebAuthnCredentialAdd(ctx, &c), "save passkey")
	audit(ctx, "self.passkey.add", "%s", name)
	return AdminPasskey{c.CredentialID, name, c.Created.UTC().Format("2006-01-02"), ""}
}

// T2Passkeys lists the passkeys of the delegated admin.
func (Admin) T2Passkeys(ctx context.Context) []AdminPasskey {
	u := xdelegated(ctx)
	l, err := store.WebAuthnCredentialList(ctx, store.AdminPasskeyPrefix+u.Name)
	xcheckf(ctx, err, "list passkeys")
	r := []AdminPasskey{}
	for _, c := range l {
		used := ""
		if !c.LastUsed.IsZero() {
			used = c.LastUsed.UTC().Format("2006-01-02")
		}
		r = append(r, AdminPasskey{c.CredentialID, c.Name, c.Created.UTC().Format("2006-01-02"), used})
	}
	return r
}

// T2PasskeyRemove removes a passkey of the delegated admin.
func (Admin) T2PasskeyRemove(ctx context.Context, credentialID string) {
	u := xdelegated(ctx)
	err := store.WebAuthnCredentialRemove(ctx, store.AdminPasskeyPrefix+u.Name, credentialID)
	if errors.Is(err, store.ErrUnknownCredentials) || errors.Is(err, bstore.ErrAbsent) {
		xusererrorf(ctx, "unknown passkey")
	}
	xcheckf(ctx, err, "remove passkey")
	audit(ctx, "self.passkey.remove", "%s", credentialID)
	pkglog.WithContext(ctx).Info("admin passkey removed", slog.String("admin", u.Name))
}

// LiveResult is returned by LiveConnections.
type LiveResult struct {
	Events    []smtplive.Event
	Last      int64 // Pass as "after" in the next call.
	GeoLoaded bool  // Whether the IP-to-country database is loaded.
}

// LiveConnections returns recent SMTP connection events with ID after "after".
// If there are none, it waits up to 25 seconds for new events. For the live
// connection map.
func (Admin) LiveConnections(ctx context.Context, after int64) LiveResult {
	xsuper(ctx)
	smtplive.Enable()
	wait := 25 * time.Second
	if after <= 0 {
		wait = 0
	}
	l, last := smtplive.Events(ctx, after, wait)
	loaded, _ := smtplive.GeoStatus()
	return LiveResult{l, last, loaded}
}
