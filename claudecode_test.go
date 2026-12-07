package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	orgID = "org-1"
	// otherMCP stands for the MCP tokens Claude Code keeps next to its login; a switch must leave them alone.
	otherMCP = `{"clickup|x":{"accessToken":"mcp"}}`
)

func newTestClient(t *testing.T) *client {
	t.Helper()
	home := t.TempDir()
	return &client{
		configDir:         filepath.Join(home, "usage"),
		claudeCredentials: filepath.Join(home, ".claude", ".credentials.json"),
		claudeConfig:      filepath.Join(home, ".claude.json"),
		loginsDir:         filepath.Join(home, ".claude-accounts"),
	}
}

func oauthBlock(accountID, refresh string, expiresAt time.Time) string {
	return fmt.Sprintf(`{"accessToken":"at-%s","refreshToken":%q,"accountUuid":%q,"organizationUuid":%q,"refreshTokenExpiresAt":%d}`,
		refresh, refresh, accountID, orgID, expiresAt.UnixMilli())
}

func accountBlock(accountID, email string) string {
	return fmt.Sprintf(`{"accountUuid":%q,"organizationUuid":%q,"emailAddress":%q,"organizationName":"Org & Co"}`,
		accountID, orgID, email)
}

// loginAs writes Claude Code's own files the way /login leaves them.
func loginAs(t *testing.T, c *client, accountID, email, refresh string) {
	t.Helper()
	writeFile(t, c.claudeCredentials, fmt.Sprintf(`{"mcpOAuth":%s,"claudeAiOauth":%s}`,
		otherMCP, oauthBlock(accountID, refresh, time.Now().Add(24*time.Hour))))
	writeFile(t, c.claudeConfig, fmt.Sprintf(`{"numStartups":3,"projects":{"/a":{"cmd":"a && b"}},"oauthAccount":%s}`,
		accountBlock(accountID, email)))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readKey(t *testing.T, path, key string, out any) {
	t.Helper()
	obj, err := readJSONObject(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(obj[key], out); err != nil {
		t.Fatalf("%s[%s]: %v", path, key, err)
	}
}

func activeRefresh(t *testing.T, c *client) string {
	t.Helper()
	var oauth struct {
		RefreshToken string `json:"refreshToken"`
	}
	readKey(t, c.claudeCredentials, oauthKey, &oauth)
	return oauth.RefreshToken
}

func savedRefresh(t *testing.T, c *client, email string) string {
	t.Helper()
	var oauth struct {
		RefreshToken string `json:"refreshToken"`
	}
	readKey(t, filepath.Join(c.loginsDir, email, savedOAuthFile), oauthKey, &oauth)
	return oauth.RefreshToken
}

func TestSwitchSavesActiveLoginAndRestoresTarget(t *testing.T) {
	c := newTestClient(t)
	loginAs(t, c, "acc-a", "a@example.com", "ra-1")
	if _, err := c.claudeLogins(); err != nil {
		t.Fatal(err)
	}
	// /login with B replaces A in Claude Code's files; A survives only through the saved copy.
	loginAs(t, c, "acc-b", "b@example.com", "rb-1")
	accounts := []*account{{Name: "a", Email: "a@example.com"}, {Name: "b", Email: "B@example.com"}}

	out, err := c.switchClaudeCode("a", accounts)
	if err != nil {
		t.Fatal(err)
	}
	if !out.changed || out.to.label() != "a@example.com" || out.from.label() != "b@example.com" {
		t.Fatalf("outcome = %+v", out)
	}
	if got := activeRefresh(t, c); got != "ra-1" {
		t.Fatalf("active refresh token = %q, want A's ra-1", got)
	}
	if got := savedRefresh(t, c, "b@example.com"); got != "rb-1" {
		t.Fatalf("B was not saved before the switch: %q", got)
	}
	var info claudeAccountInfo
	readKey(t, c.claudeConfig, accountKey, &info)
	if info.EmailAddress != "a@example.com" {
		t.Fatalf("oauthAccount still names %q", info.EmailAddress)
	}

	creds, _ := readJSONObject(c.claudeCredentials)
	if !jsonEqual(creds["mcpOAuth"], json.RawMessage(otherMCP)) {
		t.Fatalf("mcpOAuth changed: %s", creds["mcpOAuth"])
	}
	raw, _ := os.ReadFile(c.claudeConfig)
	if !strings.Contains(string(raw), `"a && b"`) || !strings.Contains(string(raw), `"numStartups": 3`) {
		t.Fatalf("other config keys changed or got HTML-escaped:\n%s", raw)
	}
	if st, _ := os.Stat(c.claudeCredentials); st.Mode().Perm() != 0o600 {
		t.Fatalf("credentials mode = %v", st.Mode().Perm())
	}

	states, err := c.claudeCodeStates(accounts)
	if err != nil {
		t.Fatal(err)
	}
	if states["a"] != claudeCodeActive || states["b"] != claudeCodeSaved {
		t.Fatalf("states = %v", states)
	}
	again, err := c.switchClaudeCode("a", accounts)
	if err != nil || again.changed {
		t.Fatalf("switching to the active login should be a no-op: %+v, %v", again, err)
	}
}

func TestStaleSessionTokenLandsInItsOwnSavedCopy(t *testing.T) {
	c := newTestClient(t)
	loginAs(t, c, "acc-b", "b@example.com", "rb-1")
	if _, err := c.claudeLogins(); err != nil {
		t.Fatal(err)
	}
	// A session still running on A refreshes and writes A's rotated token back while the config names B.
	writeFile(t, c.claudeCredentials, fmt.Sprintf(`{"claudeAiOauth":%s}`, oauthBlock("acc-a", "ra-2", time.Now().Add(time.Hour))))
	writeFile(t, filepath.Join(c.loginsDir, "a@example.com", savedOAuthFile), fmt.Sprintf(`{"claudeAiOauth":%s}`,
		oauthBlock("acc-a", "ra-1", time.Now().Add(time.Hour))))
	writeFile(t, filepath.Join(c.loginsDir, "a@example.com", savedAccountFile), accountBlock("acc-a", "a@example.com"))

	logins, err := c.claudeLogins()
	if err != nil {
		t.Fatal(err)
	}
	if logins.active.label() != "a@example.com" {
		t.Fatalf("active = %s, want a@example.com", logins.active.label())
	}
	if got := savedRefresh(t, c, "a@example.com"); got != "ra-2" {
		t.Fatalf("A's saved copy = %q, want the rotated ra-2", got)
	}
	if got := savedRefresh(t, c, "b@example.com"); got != "rb-1" {
		t.Fatalf("B's saved copy was overwritten: %q", got)
	}
}

func TestSwitchRefusesWhenTheActiveLoginCannotBeSaved(t *testing.T) {
	c := newTestClient(t)
	loginAs(t, c, "acc-b", "b@example.com", "rb-1")
	if _, err := c.claudeLogins(); err != nil {
		t.Fatal(err)
	}
	// A token without ids and without an account block cannot be filed anywhere.
	unknown := `{"claudeAiOauth":{"accessToken":"x","refreshToken":"r-unknown"}}`
	writeFile(t, c.claudeCredentials, unknown)
	writeFile(t, c.claudeConfig, `{"numStartups":1}`)

	_, err := c.switchClaudeCode("b@example.com", nil)
	if !errors.Is(err, errUnknownLogin) {
		t.Fatalf("err = %v, want errUnknownLogin", err)
	}
	if raw, _ := os.ReadFile(c.claudeCredentials); string(raw) != unknown {
		t.Fatalf("credentials changed after a refused switch: %s", raw)
	}
}

func TestSwitchRefusesAnExpiredSavedLogin(t *testing.T) {
	c := newTestClient(t)
	writeFile(t, filepath.Join(c.loginsDir, "old@example.com", savedOAuthFile), fmt.Sprintf(`{"claudeAiOauth":%s}`,
		oauthBlock("acc-old", "r-old", time.Now().Add(-time.Hour))))
	writeFile(t, filepath.Join(c.loginsDir, "old@example.com", savedAccountFile), accountBlock("acc-old", "old@example.com"))
	loginAs(t, c, "acc-b", "b@example.com", "rb-1")

	if _, err := c.switchClaudeCode("old@example.com", nil); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("err = %v, want an expiry error", err)
	}
	if got := activeRefresh(t, c); got != "rb-1" {
		t.Fatalf("active login changed to %q", got)
	}
}

func TestAnExpiredActiveLoginNeverOverwritesItsSavedCopy(t *testing.T) {
	c := newTestClient(t)
	loginAs(t, c, "acc-a", "a@example.com", "ra-1")
	if _, err := c.claudeLogins(); err != nil {
		t.Fatal(err)
	}
	// Claude Code blanks the tokens when it gives up on a login and shows "Login expired".
	writeFile(t, c.claudeCredentials, fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,`+
		`"accountUuid":"acc-a","organizationUuid":%q}}`, orgID))

	logins, err := c.claudeLogins()
	if err != nil {
		t.Fatal(err)
	}
	if got := savedRefresh(t, c, "a@example.com"); got != "ra-1" {
		t.Fatalf("saved copy = %q, want the working ra-1", got)
	}
	if logins.active != nil {
		t.Fatalf("an expired login was reported as the active saved one: %s", logins.active.label())
	}
}

func TestSwitchRefusesASavedLoginWithoutAccountDetails(t *testing.T) {
	c := newTestClient(t)
	writeFile(t, filepath.Join(c.loginsDir, "bare", savedOAuthFile), fmt.Sprintf(`{"claudeAiOauth":%s}`,
		oauthBlock("acc-bare", "r-bare", time.Now().Add(time.Hour))))
	loginAs(t, c, "acc-b", "b@example.com", "rb-1")

	if _, err := c.switchClaudeCode("bare", nil); err == nil || !strings.Contains(err.Error(), savedAccountFile) {
		t.Fatalf("err = %v, want the missing account details named", err)
	}
	var info claudeAccountInfo
	readKey(t, c.claudeConfig, accountKey, &info)
	if got := activeRefresh(t, c); got != "rb-1" || info.EmailAddress != "b@example.com" {
		t.Fatalf("Claude Code files changed: refresh %q, account %q", got, info.EmailAddress)
	}
}

func TestFindNamesAMissingLoginAndAmbiguousEmails(t *testing.T) {
	logins := &claudeLogins{saved: []*claudeLogin{
		{dir: "/x/a@example.com", info: claudeAccountInfo{EmailAddress: "a@example.com", OrganizationName: "One"}},
		{dir: "/x/a@example.com-org2", info: claudeAccountInfo{EmailAddress: "a@example.com", OrganizationName: "Two"}},
	}}
	accounts := []*account{{Name: "two", Email: "a@example.com", Organization: "Two"}, {Name: "none", Email: "n@example.com"}}

	if got, err := logins.find("two", accounts); err != nil || got.dir != "/x/a@example.com-org2" {
		t.Fatalf("find(two) = %v, %v; want the Two organization's folder", got, err)
	}
	if _, err := logins.find("none", accounts); err == nil || !strings.Contains(err.Error(), "switch --save") {
		t.Fatalf("find(none) err = %v, want the save-then-login hint", err)
	}
	if _, err := logins.find("a@example.com", accounts); err == nil || !strings.Contains(err.Error(), "matches 2") {
		t.Fatalf("find(email) err = %v, want an ambiguity error", err)
	}
	if got, err := logins.find("a@example.com-org2", accounts); err != nil || got.info.OrganizationName != "Two" {
		t.Fatalf("find(folder) = %v, %v", got, err)
	}
}

func TestSwitchWritesThroughASymlinkedConfig(t *testing.T) {
	c := newTestClient(t)
	loginAs(t, c, "acc-a", "a@example.com", "ra-1")
	if _, err := c.claudeLogins(); err != nil {
		t.Fatal(err)
	}
	loginAs(t, c, "acc-b", "b@example.com", "rb-1")
	linked := filepath.Join(t.TempDir(), "dotfiles-claude.json")
	if err := os.Rename(c.claudeConfig, linked); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linked, c.claudeConfig); err != nil {
		t.Fatal(err)
	}

	if _, err := c.switchClaudeCode("a@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(c.claudeConfig); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config is no longer a symlink: %v", err)
	}
	var info claudeAccountInfo
	readKey(t, linked, accountKey, &info)
	if info.EmailAddress != "a@example.com" {
		t.Fatalf("symlink target names %q", info.EmailAddress)
	}
}
