package webadmin

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/queue"
	"github.com/mjl-/mox/store"
)

func TestDelegatedAdmin(t *testing.T) {
	// Work on a copy of the config, account adds rewrite domains.conf.
	dir := t.TempDir()
	for _, f := range []string{"mox.conf", "domains.conf"} {
		buf, err := os.ReadFile(filepath.Join("../testdata/webadmin", f))
		tcheck(t, err, "read config")
		err = os.WriteFile(filepath.Join(dir, f), buf, 0o660)
		tcheck(t, err, "write config")
	}
	mox.ConfigStaticPath = filepath.Join(dir, "mox.conf")
	mox.ConfigDynamicPath = filepath.Join(dir, "domains.conf")
	mox.MustLoadConfig(true, false)
	err := store.Init(ctxbg)
	tcheck(t, err, "store init")
	defer func() {
		err := store.Close()
		tcheck(t, err, "store close")
	}()
	err = queue.Init()
	tcheck(t, err, "queue init")
	defer queue.Shutdown()

	api := Admin{}
	superCtx := context.WithValue(ctxbg, requestInfoCtxKey, requestInfo{AdminName: ""})
	aCtx := context.WithValue(ctxbg, requestInfoCtxKey, requestInfo{AdminName: "alice"})
	bCtx := context.WithValue(ctxbg, requestInfoCtxKey, requestInfo{AdminName: "bob"})

	// Only super admin manages admins.
	api.AdminUserAdd(superCtx, "alice", "alicepassword", []string{"mox.example"})
	api.AdminUserAdd(superCtx, "bob", "bobpassword", []string{"mox.example"})
	tneedErrorCode(t, "user:error", func() { api.AdminUserAdd(aCtx, "eve", "evepassword", nil) })
	tneedErrorCode(t, "user:error", func() { api.AdminUsers(aCtx) })

	self := api.Self(aCtx)
	if self.Super || self.Name != "alice" || !slices.Equal(self.Domains, []string{"mox.example"}) {
		t.Fatalf("bad self %#v", self)
	}
	if s := api.Self(superCtx); !s.Super {
		t.Fatalf("super not super: %#v", s)
	}

	// Super admin cannot call delegated-only methods.
	tneedErrorCode(t, "user:error", func() { api.T2Accounts(superCtx) })

	// Alice creates an account and manages it.
	acc := api.T2AccountAdd(aCtx, "alice1", "a1@mox.example", "password1234")
	tcompare(t, acc.Addresses, []string{"a1@mox.example"})
	api.T2AddressAdd(aCtx, "alice1", "a1b@mox.example")
	api.T2AccountRejectSendersSave(aCtx, "alice1", []string{"Spam.Example", "x@y.example"})
	got := api.T2Account(aCtx, "alice1")
	tcompare(t, got.RejectSenders, []string{"spam.example", "x@y.example"})
	tcompare(t, len(api.T2Accounts(aCtx)), 1)

	// Not on her domains.
	tneedErrorCode(t, "user:error", func() { api.T2AddressAdd(aCtx, "alice1", "a1@other.example") })

	// Bob cannot touch alice's account, nor the super admin's "mjl".
	tneedErrorCode(t, "user:error", func() { api.T2SetPassword(bCtx, "alice1", "password5678") })
	tneedErrorCode(t, "user:error", func() { api.T2Account(bCtx, "alice1") })
	tneedErrorCode(t, "user:error", func() { api.T2SetPassword(aCtx, "mjl", "password5678") })
	tneedErrorCode(t, "user:error", func() { api.T2AddressRemove(aCtx, "mjl", "mjl2@mox.example") })
	tcompare(t, len(api.T2Accounts(bCtx)), 0)

	// Cannot claim an address that already exists elsewhere.
	tneedErrorCode(t, "user:error", func() { api.T2AddressAdd(aCtx, "alice1", "mjl@mox.example") })

	// Last address cannot be removed.
	api.T2AddressRemove(aCtx, "alice1", "a1b@mox.example")
	tneedErrorCode(t, "user:error", func() { api.T2AddressRemove(aCtx, "alice1", "a1@mox.example") })

	// Ownership transfer by super admin.
	api.AccountOwnerSet(superCtx, "alice1", "bob")
	tneedErrorCode(t, "user:error", func() { api.T2Account(aCtx, "alice1") })
	api.T2SetPassword(bCtx, "alice1", "password5678")

	// Domain taken away: bob can no longer add addresses there.
	api.AdminUserUpdate(superCtx, "bob", nil, false)
	tneedErrorCode(t, "user:error", func() { api.T2AddressAdd(bCtx, "alice1", "new@mox.example") })

	// Disabled admin is refused.
	api.AdminUserUpdate(superCtx, "alice", []string{"mox.example"}, true)
	tneedErrorCode(t, "user:noAuth", func() { api.T2Accounts(aCtx) })

	// Password verify.
	if _, err := store.AdminUserVerify(ctxbg, "bob", "bobpassword"); err != nil {
		t.Fatalf("verify bob: %v", err)
	}
	if _, err := store.AdminUserVerify(ctxbg, "bob", "wrong"); err == nil {
		t.Fatalf("bad password accepted")
	}

	// Removing admin keeps accounts, now owned by super admin.
	api.AdminUserRemove(superCtx, "bob")
	owner, err := store.AdminAccountOwnerGet(ctxbg, "alice1")
	tcheck(t, err, "owner get")
	tcompare(t, owner, "")
	if _, ok := mox.Conf.Account("alice1"); !ok {
		t.Fatalf("account removed with admin")
	}

	if len(api.AdminAudit(superCtx, 100)) == 0 {
		t.Fatalf("no audit entries")
	}
}

func TestDelegatedAllowed(t *testing.T) {
	for _, m := range []string{"T2Accounts", "Self", "Logout", "LoginUser"} {
		if !delegatedMayCall(m) {
			t.Fatalf("%s should be allowed", m)
		}
	}
	for _, m := range []string{"Accounts", "AccountRemove", "AdminUsers", "AccountOwnerSet", "Config", "SetPassword", "AdminUserAdd"} {
		if delegatedMayCall(m) {
			t.Fatalf("%s should not be allowed", m)
		}
	}
}
