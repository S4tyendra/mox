package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mjl-/bstore"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/text/secure/precis"
)

// AdminUser is a delegated (domain) admin. It holds no mail. It can log in to the
// admin web interface with a username and password or passkey, and manage the
// accounts it created, on the domains assigned to it by the super admin.
type AdminUser struct {
	Name         string // Primary key, lower case.
	PasswordHash string
	Domains      []string // Domain names (ASCII/IDNA) this admin manages.
	Disabled     bool
	Created      time.Time `bstore:"default now"`
}

// AdminAccountOwner records which admin created an account. Accounts without a
// record were created by the super admin (or before admins existed).
type AdminAccountOwner struct {
	Account string    // Primary key.
	Admin   string    `bstore:"index"`
	Created time.Time `bstore:"default now"`
}

// AdminAudit is a log of changes made by admins.
type AdminAudit struct {
	ID      int64
	Time    time.Time `bstore:"default now,index"`
	Admin   string    `bstore:"index"` // Empty for super admin.
	Action  string
	Details string
}

// AdminPasskeyPrefix is prepended to the admin name in WebAuthnCredential.Account
// for passkeys of admins, to keep them apart from account passkeys.
const AdminPasskeyPrefix = "@admin/"

var ErrAdminUnknown = errors.New("unknown admin")

var adminNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)

func AdminNameCheck(name string) error {
	if !adminNameRegexp.MatchString(name) {
		return fmt.Errorf("admin name must be 2-64 characters of a-z, 0-9, '.', '_', '-', starting with letter or digit")
	}
	return nil
}

func adminPasswordHash(password string) (string, error) {
	if pw, err := precis.OpaqueString.String(password); err == nil {
		password = pw
	}
	if len(password) < 8 {
		return "", fmt.Errorf("password must be at least 8 characters")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(h), err
}

func AdminUserGet(ctx context.Context, name string) (AdminUser, error) {
	u := AdminUser{Name: name}
	err := AuthDB.Get(ctx, &u)
	if err == bstore.ErrAbsent {
		return u, ErrAdminUnknown
	}
	return u, err
}

func AdminUserList(ctx context.Context) ([]AdminUser, error) {
	return bstore.QueryDB[AdminUser](ctx, AuthDB).SortAsc("Name").List()
}

func AdminUserAdd(ctx context.Context, name, password string, domains []string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if err := AdminNameCheck(name); err != nil {
		return err
	}
	h, err := adminPasswordHash(password)
	if err != nil {
		return err
	}
	u := AdminUser{Name: name, PasswordHash: h, Domains: normDomains(domains)}
	err = AuthDB.Insert(ctx, &u)
	if err == bstore.ErrUnique {
		return fmt.Errorf("admin already exists")
	}
	return err
}

func AdminUserSetPassword(ctx context.Context, name, password string) error {
	h, err := adminPasswordHash(password)
	if err != nil {
		return err
	}
	return AuthDB.Write(ctx, func(tx *bstore.Tx) error {
		u := AdminUser{Name: name}
		if err := tx.Get(&u); err != nil {
			return ErrAdminUnknown
		}
		u.PasswordHash = h
		return tx.Update(&u)
	})
}

func AdminUserUpdate(ctx context.Context, name string, domains []string, disabled bool) error {
	return AuthDB.Write(ctx, func(tx *bstore.Tx) error {
		u := AdminUser{Name: name}
		if err := tx.Get(&u); err != nil {
			return ErrAdminUnknown
		}
		u.Domains = normDomains(domains)
		u.Disabled = disabled
		return tx.Update(&u)
	})
}

// AdminUserRemove removes the admin and its passkeys. Accounts created by the
// admin are kept, and become owned by the super admin.
func AdminUserRemove(ctx context.Context, name string) error {
	return AuthDB.Write(ctx, func(tx *bstore.Tx) error {
		u := AdminUser{Name: name}
		if err := tx.Get(&u); err != nil {
			return ErrAdminUnknown
		}
		if _, err := bstore.QueryTx[AdminAccountOwner](tx).FilterNonzero(AdminAccountOwner{Admin: name}).Delete(); err != nil {
			return err
		}
		if _, err := bstore.QueryTx[WebAuthnCredential](tx).FilterNonzero(WebAuthnCredential{Account: AdminPasskeyPrefix + name}).Delete(); err != nil {
			return err
		}
		wu := WebAuthnUser{Account: AdminPasskeyPrefix + name}
		if err := tx.Get(&wu); err == nil {
			if err := tx.Delete(&wu); err != nil {
				return err
			}
		}
		return tx.Delete(&u)
	})
}

// AdminUserVerify checks the password. Returns ErrAdminUnknown for unknown admin
// or bad password.
func AdminUserVerify(ctx context.Context, name, password string) (AdminUser, error) {
	u, err := AdminUserGet(ctx, strings.ToLower(strings.TrimSpace(name)))
	if err != nil {
		// Spend time anyway, to not leak which names exist.
		bcrypt.CompareHashAndPassword([]byte("$2a$10$0000000000000000000000000000000000000000000000000000."), []byte(password))
		return AdminUser{}, ErrAdminUnknown
	}
	if pw, err := precis.OpaqueString.String(password); err == nil {
		password = pw
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
		return AdminUser{}, ErrAdminUnknown
	}
	return u, nil
}

func (u AdminUser) HasDomain(d string) bool {
	return slices.Contains(u.Domains, strings.ToLower(d))
}

func normDomains(l []string) []string {
	out := []string{}
	for _, d := range l {
		d = strings.ToLower(strings.Trim(strings.TrimSpace(d), "."))
		if d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out
}

// AdminAccountOwnerGet returns the admin that created the account, or "" for the
// super admin.
func AdminAccountOwnerGet(ctx context.Context, account string) (string, error) {
	o := AdminAccountOwner{Account: account}
	err := AuthDB.Get(ctx, &o)
	if err == bstore.ErrAbsent {
		return "", nil
	}
	return o.Admin, err
}

func AdminAccountOwnerSet(ctx context.Context, account, admin string) error {
	return AuthDB.Write(ctx, func(tx *bstore.Tx) error {
		o := AdminAccountOwner{Account: account}
		if err := tx.Get(&o); err == nil {
			if admin == "" {
				return tx.Delete(&o)
			}
			o.Admin = admin
			return tx.Update(&o)
		} else if err != bstore.ErrAbsent {
			return err
		}
		if admin == "" {
			return nil
		}
		o.Admin = admin
		return tx.Insert(&o)
	})
}

func AdminAccountOwnerRemove(ctx context.Context, account string) error {
	_, err := bstore.QueryDB[AdminAccountOwner](ctx, AuthDB).FilterNonzero(AdminAccountOwner{Account: account}).Delete()
	return err
}

// AdminOwnedAccounts returns the names of accounts created by admin.
func AdminOwnedAccounts(ctx context.Context, admin string) ([]string, error) {
	l, err := bstore.QueryDB[AdminAccountOwner](ctx, AuthDB).FilterNonzero(AdminAccountOwner{Admin: admin}).List()
	if err != nil {
		return nil, err
	}
	names := make([]string, len(l))
	for i, o := range l {
		names[i] = o.Account
	}
	slices.Sort(names)
	return names, nil
}

// AdminAccountOwners returns account => admin for all accounts created by admins.
func AdminAccountOwners(ctx context.Context) (map[string]string, error) {
	l, err := bstore.QueryDB[AdminAccountOwner](ctx, AuthDB).List()
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, o := range l {
		m[o.Account] = o.Admin
	}
	return m, nil
}

func AdminAuditAdd(ctx context.Context, admin, action, details string) error {
	return AuthDB.Insert(ctx, &AdminAudit{Admin: admin, Action: action, Details: details})
}

// AdminAuditList returns the most recent entries, for admin if not empty.
func AdminAuditList(ctx context.Context, admin string, limit int) ([]AdminAudit, error) {
	q := bstore.QueryDB[AdminAudit](ctx, AuthDB)
	if admin != "" {
		q.FilterNonzero(AdminAudit{Admin: admin})
	}
	return q.SortDesc("ID").Limit(limit).List()
}
