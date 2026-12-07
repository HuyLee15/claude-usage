package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	savedOAuthFile   = "credentials.json"
	savedAccountFile = "oauthAccount.json"
	// oauthKey and accountKey are where Claude Code keeps its login in .credentials.json and .claude.json.
	oauthKey   = "claudeAiOauth"
	accountKey = "oauthAccount"
)

// Claude Code state of an account, reported as claude_code in --json.
const (
	claudeCodeActive = "active"
	claudeCodeSaved  = "saved"
)

var (
	errNoClaudeCodeLogin = errors.New("no Claude Code login on this machine")
	errUnknownLogin      = errors.New("cannot tell which account the current Claude Code login belongs to: run /login in Claude Code once")
)

// claudeLoginID is the part of Claude Code's claudeAiOauth block this tool reads; the block itself is copied verbatim.
type claudeLoginID struct {
	AccountUUID           string `json:"accountUuid"`
	OrganizationUUID      string `json:"organizationUuid"`
	RefreshTokenExpiresAt int64  `json:"refreshTokenExpiresAt"`
	// RefreshToken is empty once Claude Code gives up on a login ("Login expired"); such a login is not worth saving.
	RefreshToken string `json:"refreshToken"`
}

// claudeAccountInfo is the part of Claude Code's oauthAccount block this tool reads.
type claudeAccountInfo struct {
	AccountUUID      string `json:"accountUuid"`
	OrganizationUUID string `json:"organizationUuid"`
	EmailAddress     string `json:"emailAddress"`
	OrganizationName string `json:"organizationName"`
}

// claudeLogin is one Claude Code login: the raw blocks Claude Code stores plus the ids parsed from them.
type claudeLogin struct {
	// dir is the folder a saved login lives in; empty for a login read from Claude Code's own files.
	dir   string
	oauth json.RawMessage
	// account is nil when nothing read alongside the token describes this login.
	account json.RawMessage
	id      claudeLoginID
	info    claudeAccountInfo
}

func (l *claudeLogin) same(other *claudeLogin) bool {
	return l.id.AccountUUID != "" && l.id.AccountUUID == other.id.AccountUUID &&
		l.id.OrganizationUUID == other.id.OrganizationUUID
}

// expired reports a login Claude Code can only renew with a browser login: no refresh token, or one past its lifetime.
func (l *claudeLogin) expired(now time.Time) bool {
	return l.id.RefreshToken == "" ||
		(l.id.RefreshTokenExpiresAt > 0 && now.After(time.UnixMilli(l.id.RefreshTokenExpiresAt)))
}

func (l *claudeLogin) label() string {
	if l.info.EmailAddress != "" {
		return l.info.EmailAddress
	}
	return l.id.AccountUUID
}

// parseClaudeLogin reads the ids from the raw blocks; an account block describing a different login is dropped.
func parseClaudeLogin(oauth, account json.RawMessage) (*claudeLogin, error) {
	var info claudeAccountInfo

	login := &claudeLogin{oauth: oauth}
	if err := json.Unmarshal(oauth, &login.id); err != nil {
		return nil, fmt.Errorf("parse %s: %w", oauthKey, err)
	}
	if !isJSONObject(account) {
		return login, nil
	}
	if err := json.Unmarshal(account, &info); err != nil {
		return nil, fmt.Errorf("parse %s: %w", accountKey, err)
	}
	if login.id.AccountUUID == "" {
		// Credentials from older Claude Code versions carry no ids, so the account block is the only source.
		login.id.AccountUUID, login.id.OrganizationUUID = info.AccountUUID, info.OrganizationUUID
	}
	if info.AccountUUID != login.id.AccountUUID ||
		(login.id.OrganizationUUID != "" && info.OrganizationUUID != login.id.OrganizationUUID) {
		return login, nil
	}
	login.account, login.info = account, info
	return login, nil
}

// activeLogin reads the login Claude Code currently uses.
func (c *client) activeLogin() (*claudeLogin, error) {
	creds, err := readJSONObject(c.claudeCredentials)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errNoClaudeCodeLogin
	}
	if err != nil {
		return nil, err
	}
	if !isJSONObject(creds[oauthKey]) {
		return nil, errNoClaudeCodeLogin
	}
	cfg, err := readJSONObject(c.claudeConfig)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return parseClaudeLogin(creds[oauthKey], cfg[accountKey])
}

// savedLogins lists the logins under the logins dir; folders without a saved token are not logins and are skipped.
func (c *client) savedLogins() ([]*claudeLogin, error) {
	var logins []*claudeLogin

	entries, err := os.ReadDir(c.loginsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", c.loginsDir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		login, err := readSavedLogin(filepath.Join(c.loginsDir, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		logins = append(logins, login)
	}
	return logins, nil
}

func readSavedLogin(dir string) (*claudeLogin, error) {
	creds, err := readJSONObject(filepath.Join(dir, savedOAuthFile))
	if err != nil {
		return nil, err
	}
	if !isJSONObject(creds[oauthKey]) {
		return nil, fmt.Errorf("%s: no %s block", filepath.Join(dir, savedOAuthFile), oauthKey)
	}
	account, err := os.ReadFile(filepath.Join(dir, savedAccountFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", filepath.Join(dir, savedAccountFile), err)
	}
	login, err := parseClaudeLogin(creds[oauthKey], account)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	login.dir = dir
	return login, nil
}

// saveLogin copies a login into the logins dir, reusing the folder that already holds the same account.
func (c *client) saveLogin(login *claudeLogin, saved []*claudeLogin) (*claudeLogin, error) {
	var existing *claudeLogin

	for _, s := range saved {
		if s.same(login) {
			existing = s
			break
		}
	}
	out := *login
	if out.account == nil && existing != nil {
		// A session still running on this account rewrote its token after a switch; the saved description still fits.
		out.account, out.info = existing.account, existing.info
	}
	if out.account == nil || out.id.AccountUUID == "" {
		return nil, errUnknownLogin
	}
	if existing != nil && jsonEqual(existing.oauth, out.oauth) && jsonEqual(existing.account, out.account) {
		return existing, nil
	}
	if existing != nil {
		out.dir = existing.dir
	} else {
		out.dir = c.newLoginDir(&out)
	}
	creds, err := encodeJSON(map[string]json.RawMessage{oauthKey: out.oauth}, false)
	if err != nil {
		return nil, err
	}
	account, err := encodeJSON(out.account, true)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(out.dir, savedOAuthFile), creds); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(out.dir, savedAccountFile), account); err != nil {
		return nil, err
	}
	return &out, nil
}

// newLoginDir names a folder after the account's email, or its id when the email cannot be a folder name.
func (c *client) newLoginDir(login *claudeLogin) string {
	name := login.info.EmailAddress
	if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
		name = login.id.AccountUUID
	}
	dir := filepath.Join(c.loginsDir, name)
	if _, err := os.Stat(dir); err == nil {
		// The folder already holds the same email under another organization.
		dir += "-" + cmp.Or(login.id.OrganizationUUID, login.id.AccountUUID)
	}
	return dir
}

// claudeLogins is Claude Code's active login plus every saved one.
type claudeLogins struct {
	// active is nil when Claude Code is logged out.
	active *claudeLogin
	saved  []*claudeLogin
}

// loadClaudeLogins saves the active login before anything else, so the copy a later switch or /login relies on
// always carries Claude Code's newest refresh token. Caller holds the config-dir lock.
func (c *client) loadClaudeLogins() (*claudeLogins, error) {
	saved, err := c.savedLogins()
	if err != nil {
		return nil, err
	}
	active, err := c.activeLogin()
	if errors.Is(err, errNoClaudeCodeLogin) {
		return &claudeLogins{saved: saved}, nil
	}
	if err != nil {
		return nil, err
	}
	if active.expired(time.Now()) {
		// Saving it would overwrite a copy that may still work with one Claude Code can no longer use.
		return &claudeLogins{saved: saved}, nil
	}
	stored, err := c.saveLogin(active, saved)
	if err != nil {
		return nil, err
	}
	logins := &claudeLogins{active: stored, saved: saved}
	i := slices.IndexFunc(saved, func(s *claudeLogin) bool { return s.dir == stored.dir })
	if i < 0 {
		logins.saved = append(logins.saved, stored)
		slices.SortFunc(logins.saved, func(a, b *claudeLogin) int { return strings.Compare(a.dir, b.dir) })
	} else {
		logins.saved[i] = stored
	}
	return logins, nil
}

// claudeLogins reads the logins under the config-dir lock.
func (c *client) claudeLogins() (*claudeLogins, error) {
	unlock, err := lockConfigDir(c.configDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return c.loadClaudeLogins()
}

// forAccount matches a claude-usage account to a saved login by email, then by organization name when the email
// is saved under several organizations.
func (l *claudeLogins) forAccount(acc *account) *claudeLogin {
	var match *claudeLogin

	for _, s := range l.saved {
		if acc.Email == "" || !strings.EqualFold(s.info.EmailAddress, acc.Email) {
			continue
		}
		if match == nil || s.info.OrganizationName == acc.Organization {
			match = s
		}
	}
	return match
}

// find resolves a claude-usage account name, an email or a saved folder name to one saved login.
func (l *claudeLogins) find(query string, accounts []*account) (*claudeLogin, error) {
	var matches []*claudeLogin

	for _, acc := range accounts {
		if acc.Name != query {
			continue
		}
		if login := l.forAccount(acc); login != nil {
			return login, nil
		}
		return nil, fmt.Errorf("no saved Claude Code login for %s (%s): run `claude-usage switch --save`, "+
			"then /login with that account in Claude Code", acc.Name, acc.Email)
	}
	for _, s := range l.saved {
		if strings.EqualFold(s.info.EmailAddress, query) || filepath.Base(s.dir) == query {
			matches = append(matches, s)
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no saved Claude Code login matches %q: run `claude-usage switch` to list them", query)
	case 1:
		return matches[0], nil
	}
	return nil, fmt.Errorf("%q matches %d saved logins: pass the folder name `claude-usage switch` lists", query, len(matches))
}

// states reports, per claude-usage account name, whether Claude Code uses it now or can switch to it.
func (l *claudeLogins) states(accounts []*account) map[string]string {
	states := make(map[string]string, len(accounts))
	for _, acc := range accounts {
		login := l.forAccount(acc)
		switch {
		case login == nil:
		case l.active != nil && login.same(l.active):
			states[acc.Name] = claudeCodeActive
		default:
			states[acc.Name] = claudeCodeSaved
		}
	}
	return states
}

// loginJSON is one saved login as `switch --json` prints it for the panel.
type loginJSON struct {
	// Folder is the saved folder's name; it is unique, so the panel passes it back to `switch`.
	Folder       string `json:"folder"`
	Email        string `json:"email,omitempty"`
	Organization string `json:"organization,omitempty"`
	// Account is the claude-usage account with the same email, if any.
	Account    string     `json:"account,omitempty"`
	Active     bool       `json:"active,omitempty"`
	Expired    bool       `json:"expired,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
}

func (l *claudeLogins) toJSON(accounts []*account) []loginJSON {
	names := l.accountNames(accounts)
	out := make([]loginJSON, 0, len(l.saved))
	now := time.Now()
	for _, s := range l.saved {
		item := loginJSON{
			Folder:       filepath.Base(s.dir),
			Email:        s.info.EmailAddress,
			Organization: s.info.OrganizationName,
			Account:      names[s.dir],
			Active:       l.active != nil && s.same(l.active),
			Expired:      s.expired(now),
		}
		if at := s.id.RefreshTokenExpiresAt; at > 0 {
			validUntil := time.UnixMilli(at)
			item.ValidUntil = &validUntil
		}
		out = append(out, item)
	}
	return out
}

// accountNames maps a saved login's folder to the claude-usage account with the same email.
func (l *claudeLogins) accountNames(accounts []*account) map[string]string {
	names := make(map[string]string, len(accounts))
	for _, acc := range accounts {
		if login := l.forAccount(acc); login != nil {
			names[login.dir] = acc.Name
		}
	}
	return names
}

// claudeCodeStates saves the active Claude Code login and reports each account's Claude Code state.
func (c *client) claudeCodeStates(accounts []*account) (map[string]string, error) {
	logins, err := c.claudeLogins()
	if err != nil {
		return nil, err
	}
	return logins.states(accounts), nil
}

// switchOutcome is what one switch did, for the message shown afterwards.
type switchOutcome struct {
	from    *claudeLogin
	to      *claudeLogin
	changed bool
}

// switchClaudeCode saves the active login, then points Claude Code's credentials and account config at the target.
func (c *client) switchClaudeCode(query string, accounts []*account) (switchOutcome, error) {
	if runtime.GOOS == "darwin" {
		return switchOutcome{}, errors.New("macOS keeps the Claude Code login in the Keychain, which switch does not touch")
	}
	unlock, err := lockConfigDir(c.configDir)
	if err != nil {
		return switchOutcome{}, err
	}
	defer unlock()

	logins, err := c.loadClaudeLogins()
	if err != nil {
		return switchOutcome{}, fmt.Errorf("save the current Claude Code login: %w", err)
	}
	target, err := logins.find(query, accounts)
	if err != nil {
		return switchOutcome{}, err
	}
	out := switchOutcome{from: logins.active, to: target}
	if logins.active != nil && target.same(logins.active) {
		return out, nil
	}
	if target.account == nil {
		// Without it Claude Code would get a token whose account it cannot name.
		return out, fmt.Errorf("%s has no matching %s: /login with that account in Claude Code once", target.dir, savedAccountFile)
	}
	if target.expired(time.Now()) {
		return out, fmt.Errorf("the saved login of %s has expired: /login with it in Claude Code again", target.label())
	}
	if err := setJSONKey(c.claudeCredentials, oauthKey, target.oauth, false); err != nil {
		return out, err
	}
	if err := setJSONKey(c.claudeConfig, accountKey, target.account, true); err != nil {
		return out, fmt.Errorf("credentials now hold %s but its account details did not update: %w", target.label(), err)
	}
	out.changed = true
	return out, nil
}

// runningClaudeCode counts Claude Code processes, which keep the token they already loaded until restarted;
// -1 means the count is unknown on this platform.
func runningClaudeCode() int {
	if runtime.GOOS != "linux" {
		return -1
	}
	count := 0
	comms, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, path := range comms {
		comm, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(comm)) == "claude" {
			count++
		}
	}
	return count
}

// setJSONKey replaces one top-level key of a Claude Code file and keeps every other key as it was.
func setJSONKey(path, key string, value json.RawMessage, indent bool) error {
	// Writing through the link keeps a dotfile symlink pointing where its owner set it up.
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		target = path
	} else if err != nil {
		return fmt.Errorf("resolve %s: %w", path, err)
	}
	obj, err := readJSONObject(target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	obj[key] = value
	data, err := encodeJSON(obj, indent)
	if err != nil {
		return err
	}
	return writeFileAtomic(target, data)
}

func readJSONObject(path string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return obj, nil
}

// encodeJSON matches how Claude Code writes its files: no HTML escaping and no trailing newline.
func encodeJSON(v any, indent bool) ([]byte, error) {
	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode JSON: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

func jsonEqual(a, b json.RawMessage) bool {
	var ca, cb bytes.Buffer

	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return false
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}
