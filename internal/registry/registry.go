// Package registry knows every provider type: what to ask the user, how to
// connect an account (OAuth, app keys, MEGAcmd session, ...), and how to
// build the adapter from the config and the keyring. The CLI wizard and the
// web dashboard both use it, so connecting works the same way everywhere.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/oauth2"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/oauth"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/b2"
	"github.com/3zzozi/waha-pool/internal/providers/box"
	"github.com/3zzozi/waha-pool/internal/providers/dropbox"
	"github.com/3zzozi/waha-pool/internal/providers/filen"
	"github.com/3zzozi/waha-pool/internal/providers/gdrive"
	"github.com/3zzozi/waha-pool/internal/providers/httpx"
	"github.com/3zzozi/waha-pool/internal/providers/koofr"
	"github.com/3zzozi/waha-pool/internal/providers/localdir"
	"github.com/3zzozi/waha-pool/internal/providers/mega"
	"github.com/3zzozi/waha-pool/internal/providers/onedrive"
	"github.com/3zzozi/waha-pool/internal/providers/pcloud"
	"github.com/3zzozi/waha-pool/internal/secrets"
)

// Field is something the user enters when connecting.
type Field struct {
	Name     string `json:"name"`
	Secret   bool   `json:"secret"`
	Required bool   `json:"required"`
	// Example is a harmless placeholder shown in the form.
	Example string `json:"example,omitempty"`
}

// Link is a direct link used in a setup guide.
type Link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Type describes a provider type.
type Type struct {
	Kind         string  `json:"kind"`
	Name         string  `json:"name"`
	FreeTier     string  `json:"free_tier"`
	Auth         string  `json:"auth"` // oauth, credentials, megacmd, filen, local
	Fields       []Field `json:"fields"`
	Steps        int     `json:"steps"` // guide steps are i18n keys guide.<kind>.1..N
	Links        []Link  `json:"links"`
	Experimental bool    `json:"experimental,omitempty"`
	Available    bool    `json:"available"`
}

var types = []Type{
	{Kind: "gdrive", Name: "Google Drive", FreeTier: "15 GB (shared with Gmail and Photos)", Auth: "oauth", Steps: 5,
		Fields: []Field{{Name: "client_id", Required: true, Example: "1234-abc.apps.googleusercontent.com"}, {Name: "client_secret", Secret: true, Required: true}},
		Links: []Link{{"Google Cloud console", "https://console.cloud.google.com/"}, {"Enable the Drive API", "https://console.cloud.google.com/apis/library/drive.googleapis.com"},
			{"OAuth consent screen", "https://console.cloud.google.com/auth/overview"}, {"Create a Desktop app client", "https://console.cloud.google.com/auth/clients"}}},
	{Kind: "onedrive", Name: "OneDrive", FreeTier: "5 GB", Auth: "oauth", Steps: 4,
		Fields: []Field{{Name: "client_id", Required: true, Example: "00000000-0000-0000-0000-000000000000"}},
		Links:  []Link{{"Microsoft Entra app registrations", "https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade"}}},
	{Kind: "dropbox", Name: "Dropbox", FreeTier: "2 GB", Auth: "oauth", Steps: 4,
		Fields: []Field{{Name: "app_key", Required: true}},
		Links:  []Link{{"Dropbox App Console", "https://www.dropbox.com/developers/apps"}}},
	{Kind: "box", Name: "Box", FreeTier: "10 GB (250 MB per file)", Auth: "oauth", Steps: 4,
		Fields: []Field{{Name: "client_id", Required: true}, {Name: "client_secret", Secret: true, Required: true}},
		Links:  []Link{{"Box Developer Console", "https://app.box.com/developers/console"}}},
	{Kind: "pcloud", Name: "pCloud", FreeTier: "up to 10 GB", Auth: "oauth", Steps: 3,
		Fields: []Field{{Name: "client_id", Required: true}, {Name: "client_secret", Secret: true, Required: true}},
		Links:  []Link{{"pCloud My Apps", "https://docs.pcloud.com/my_apps/"}}},
	{Kind: "b2", Name: "Backblaze B2", FreeTier: "10 GB", Auth: "credentials", Steps: 5,
		Fields: []Field{{Name: "key_id", Required: true}, {Name: "application_key", Secret: true, Required: true},
			{Name: "bucket", Example: "yourname-waha-pool"}, {Name: "capacity_gb", Required: true, Example: "10"}},
		Links: []Link{{"Sign in to Backblaze", "https://secure.backblaze.com/user_signin.htm"},
			{"Caps & Alerts guide", "https://www.backblaze.com/docs/cloud-storage-create-and-manage-caps-and-alerts"}}},
	{Kind: "koofr", Name: "Koofr", FreeTier: "10 GB", Auth: "credentials", Steps: 3,
		Fields: []Field{{Name: "email", Required: true, Example: "you@example.com"}, {Name: "app_password", Secret: true, Required: true}},
		Links:  []Link{{"Koofr", "https://app.koofr.net"}, {"Create an app password", "https://koofr.eu/help/linking-koofr-with-desktops/how-to-generate-an-application-specific-password-in-koofr/"}}},
	{Kind: "mega", Name: "MEGA (via MEGAcmd)", FreeTier: "20 GB (unverified)", Auth: "megacmd", Steps: 3,
		Fields: []Field{{Name: "email", Required: true, Example: "you@example.com"}, {Name: "capacity_gb", Example: "20"}},
		Links:  []Link{{"Install MEGAcmd", "https://mega.io/cmd"}, {"MEGAcmd on GitHub", "https://github.com/meganz/MEGAcmd"}}},
	{Kind: "filen", Name: "Filen (experimental)", FreeTier: "unverified", Auth: "filen", Steps: 2, Experimental: true,
		Fields: []Field{{Name: "email", Required: true}, {Name: "password", Secret: true, Required: true}, {Name: "two_factor_code"}},
		Links:  []Link{{"Filen terms", "https://filen.io/terms"}}},
	{Kind: "local", Name: "Local folder or drive", FreeTier: "your disk", Auth: "local", Steps: 2,
		Fields: []Field{{Name: "path", Required: true, Example: "/Volumes/Backup/waha"}, {Name: "capacity_gb"}, {Name: "domain"}}},
}

// Types returns the catalog.
func Types() []Type {
	out := make([]Type, len(types))
	copy(out, types)
	for i := range out {
		out[i].Available = out[i].Kind != "filen" || filen.Available
	}
	return out
}

// Lookup finds a type.
func Lookup(kind string) (Type, bool) {
	for _, t := range Types() {
		if t.Kind == kind {
			return t, true
		}
	}
	return Type{}, false
}

// Env gives the registry what it needs from the caller.
type Env struct {
	Secrets secrets.Store
	PoolID  string
	// OpenURL shows an authorization URL (open the browser and/or print it).
	OpenURL func(string) error
	// SetSetting persists a non-secret setting discovered later (e.g. the
	// Google Drive folder id).
	SetSetting func(providerID, key, value string)
	TempDir    string
}

func (e Env) secretName(providerID, field string) string {
	return secrets.Name(e.PoolID, providerID, field)
}

func (e Env) getSecret(providerID, field string) (string, error) {
	b, err := e.Secrets.Get(e.secretName(providerID, field))
	if errors.Is(err, secrets.ErrNotFound) {
		return "", fmt.Errorf("%w: credential %q for %s is missing from the keyring; reconnect the provider", providers.ErrUnauthorized, field, providerID)
	}
	return string(b), err
}

// ForgetSecrets deletes a provider's stored credentials.
func ForgetSecrets(env Env, p config.Provider) error {
	var errs []error
	for _, f := range []string{"token", "client_secret", "application_key", "app_password", "session"} {
		errs = append(errs, env.Secrets.Delete(env.secretName(p.ID, f)))
	}
	return errors.Join(errs...)
}

func gb(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("capacity must be a positive number of GB, got %q", s)
	}
	return int64(f * (1 << 30)), nil
}

// oauthSetup describes a provider's OAuth details.
func oauthSetup(kind string, s map[string]string, secret string) (*oauth.Flow, error) {
	switch kind {
	case "gdrive":
		return &oauth.Flow{Config: gdrive.OAuthConfig(s["client_id"], secret), ExtraAuthParams: gdrive.AuthParams}, nil
	case "onedrive":
		return &oauth.Flow{Config: onedrive.OAuthConfig(s["client_id"]), RedirectHost: "localhost"}, nil
	case "dropbox":
		return &oauth.Flow{Config: dropbox.OAuthConfig(s["app_key"]), ExtraAuthParams: dropbox.AuthParams,
			RedirectHost: "localhost", Port: dropbox.RedirectPort}, nil
	case "box":
		return &oauth.Flow{Config: box.OAuthConfig(s["client_id"], secret), DisablePKCE: true}, nil
	case "pcloud":
		return &oauth.Flow{Config: pcloud.OAuthConfig(s["client_id"], secret), DisablePKCE: true, AllowNoRefreshToken: true,
			TokenURL: func(q url.Values) string { return pcloud.TokenURL(q.Get("hostname")) }}, nil
	}
	return nil, fmt.Errorf("unknown OAuth provider %q", kind)
}

func (e Env) oauthClient(p config.Provider) (*http.Client, error) {
	secret := ""
	if p.Type == "gdrive" || p.Type == "box" || p.Type == "pcloud" {
		var err error
		if secret, err = e.getSecret(p.ID, "client_secret"); err != nil {
			return nil, err
		}
	}
	flow, err := oauthSetup(p.Type, p.Settings, secret)
	if err != nil {
		return nil, err
	}
	raw, err := e.getSecret(p.ID, "token")
	if err != nil {
		return nil, err
	}
	var tok oauth2.Token
	if err := json.Unmarshal([]byte(raw), &tok); err != nil {
		return nil, fmt.Errorf("stored token for %s is corrupt; reconnect", p.ID)
	}
	cfg := *flow.Config
	if p.Type == "pcloud" {
		cfg.Endpoint.TokenURL = pcloud.TokenURL(p.Settings["api_host"])
	}
	save := func(t *oauth2.Token) error {
		b, _ := json.Marshal(t) //nolint:gosec // the token is stored in the keyring, never logged
		return e.Secrets.Set(e.secretName(p.ID, "token"), b)
	}
	base := &http.Client{Transport: httpx.NewClient().Transport}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	src := oauth.SavingTokenSource(cfg.TokenSource(ctx, &tok), &tok, save)
	return oauth2.NewClient(ctx, src), nil
}

// Build constructs a provider adapter from its config entry and stored
// credentials. It makes no network calls.
func Build(env Env, p config.Provider) (providers.Provider, error) {
	s := p.Settings
	if s == nil {
		s = map[string]string{}
	}
	setter := func(key string) func(string) {
		return func(v string) {
			if env.SetSetting != nil {
				env.SetSetting(p.ID, key, v)
			}
		}
	}
	switch p.Type {
	case "gdrive", "onedrive", "dropbox", "box", "pcloud":
		c, err := env.oauthClient(p)
		if err != nil {
			return nil, err
		}
		switch p.Type {
		case "gdrive":
			return gdrive.New(gdrive.Config{ID: p.ID, HTTPClient: c, FolderID: s["folder_id"], OnFolderID: setter("folder_id")})
		case "onedrive":
			return onedrive.New(onedrive.Config{ID: p.ID, HTTPClient: c})
		case "dropbox":
			return dropbox.New(dropbox.Config{ID: p.ID, HTTPClient: c})
		case "box":
			return box.New(box.Config{ID: p.ID, HTTPClient: c, FolderID: s["folder_id"], OnFolderID: setter("folder_id")})
		default:
			return pcloud.New(pcloud.Config{ID: p.ID, HTTPClient: c, APIHost: s["api_host"]})
		}
	case "b2":
		key, err := env.getSecret(p.ID, "application_key")
		if err != nil {
			return nil, err
		}
		capacity, err := gb(s["capacity_gb"])
		if err != nil {
			return nil, err
		}
		return b2.New(b2.Config{ID: p.ID, KeyID: s["key_id"], ApplicationKey: key, Bucket: s["bucket"], Capacity: capacity})
	case "koofr":
		pw, err := env.getSecret(p.ID, "app_password")
		if err != nil {
			return nil, err
		}
		return koofr.New(koofr.Config{ID: p.ID, Email: s["email"], AppPassword: pw})
	case "mega":
		session, err := env.getSecret(p.ID, "session")
		if err != nil {
			return nil, err
		}
		dir, err := mega.FindMEGAcmd()
		if err != nil {
			return nil, err
		}
		capacity, err := gb(s["capacity_gb"])
		if err != nil {
			return nil, err
		}
		return mega.New(mega.Config{ID: p.ID, Email: s["email"], Session: session, Runner: mega.ExecRunner{Dir: dir},
			Capacity: capacity, TempDir: env.TempDir})
	case "filen":
		return buildFilen(env, p)
	case "local":
		capacity, err := gb(s["capacity_gb"])
		if err != nil {
			return nil, err
		}
		return localdir.New(p.ID, s["path"], localdir.Options{Capacity: capacity, Domain: s["domain"]})
	}
	return nil, fmt.Errorf("unknown provider type %q", p.Type)
}

// Connect sets up a new account: it runs OAuth (opening the browser via
// env.OpenURL) or validates the entered credentials, stores secrets in the
// keyring, and checks the connection. It returns the config entry.
func Connect(ctx context.Context, env Env, kind, id string, fields map[string]string) (config.Provider, error) {
	t, ok := Lookup(kind)
	if !ok {
		return config.Provider{}, fmt.Errorf("unknown provider type %q", kind)
	}
	if !t.Available {
		return config.Provider{}, errors.New(filen.BuildHintText())
	}
	for _, f := range t.Fields {
		if f.Required && strings.TrimSpace(fields[f.Name]) == "" {
			return config.Provider{}, fmt.Errorf("%s: %q is required", t.Name, f.Name)
		}
	}
	p := config.Provider{ID: id, Type: kind, Settings: map[string]string{}}
	put := func(field, v string) error { return env.Secrets.Set(env.secretName(id, field), []byte(v)) }
	for _, f := range t.Fields {
		if v := strings.TrimSpace(fields[f.Name]); v != "" && !f.Secret {
			p.Settings[f.Name] = v
		}
	}
	switch t.Auth {
	case "oauth":
		secret := strings.TrimSpace(fields["client_secret"])
		flow, err := oauthSetup(kind, p.Settings, secret)
		if err != nil {
			return p, err
		}
		flow.OpenURL = env.OpenURL
		tok, err := flow.Run(ctx)
		if err != nil {
			return p, err
		}
		if kind == "pcloud" {
			p.Settings["api_host"] = flow.Callback.Get("hostname")
			if p.Settings["api_host"] != "eapi.pcloud.com" {
				p.Settings["api_host"] = "api.pcloud.com"
			}
		}
		if secret != "" {
			if err := put("client_secret", secret); err != nil {
				return p, err
			}
		}
		b, _ := json.Marshal(tok) //nolint:gosec // stored in the keyring, never logged
		if err := put("token", string(b)); err != nil {
			return p, err
		}
	case "credentials":
		for _, f := range t.Fields {
			if f.Secret {
				if err := put(f.Name, strings.TrimSpace(fields[f.Name])); err != nil {
					return p, err
				}
			}
		}
	case "megacmd":
		dir, err := mega.FindMEGAcmd()
		if err != nil {
			return p, err
		}
		session, err := mega.CurrentSession(ctx, mega.ExecRunner{Dir: dir})
		if err != nil {
			return p, err
		}
		if err := put("session", session); err != nil {
			return p, err
		}
	case "filen":
		session, err := filenLogin(ctx, fields)
		if err != nil {
			return p, err
		}
		if err := put("session", string(session)); err != nil {
			return p, err
		}
	case "local":
	}
	prov, err := Build(env, p)
	if err != nil {
		_ = ForgetSecrets(env, p)
		return p, err
	}
	if err := prov.HealthCheck(ctx); err != nil {
		_ = ForgetSecrets(env, p)
		return p, fmt.Errorf("connected, but the connection test failed: %w", err)
	}
	return p, nil
}
