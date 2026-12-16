package gcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"google.golang.org/api/option"
)

// googleAPIsDomain is the domain a credential config may send a token
// exchange, a token introspection or a service account impersonation to (a
// service account key's token_uri may also name accounts.google.com).
// The plugin calls only googleapis.com APIs, so a config's universe_domain
// does not widen it: the config's author sets that field too.
const googleAPIsDomain = "googleapis.com"

// Google services a credential config's URLs may name: the Security Token
// Service takes token_url, token_info_url and revoke_url, the IAM Service Account
// Credentials API takes service_account_impersonation_url, and Google's OAuth
// 2.0 token endpoint takes a service account key's token_uri. Any other
// googleapis.com service is refused: some of them keep what is posted to them
// where the config's author could read it.
const (
	stsService             = "sts"
	iamCredentialsService  = "iamcredentials"
	oauth2Service          = "oauth2"
	tokenServiceHostSuffix = `(?:\.mtls)?\.googleapis\.com$`
	hostLabel              = `[a-z0-9](?:[a-z0-9-]*[a-z0-9])?`
)

// googleServiceHost returns the host names Google serves a service under:
// the global endpoint, a location's (`<loc>.sts`, `<loc>-sts`, `sts.<loc>`),
// a regional endpoint (`sts.<loc>.rep`), a Private Service Connect endpoint
// (`sts-<name>.p`), each with or without `.mtls`.
func googleServiceHost(service string) *regexp.Regexp {
	return regexp.MustCompile(`^(?:` +
		service + `|` +
		hostLabel + `\.` + service + `|` +
		hostLabel + `-` + service + `|` +
		service + `\.` + hostLabel + `|` +
		service + `\.` + hostLabel + `\.rep|` +
		service + `-` + hostLabel + `\.p` +
		`)` + tokenServiceHostSuffix)
}

var (
	stsHost            = googleServiceHost(stsService)
	iamCredentialsHost = googleServiceHost(iamCredentialsService)
	// oauth2TokenHost is where a service account key may send its signed
	// token request: oauth2.googleapis.com in every form above, or
	// accounts.google.com, which older keys name.
	oauth2TokenHost = regexp.MustCompile(googleServiceHost(oauth2Service).String() + `|^accounts\.google\.com$`)
)

// externalAccountAuthorizedUser is the type gcloud gives the credentials file
// of a workforce identity federation user login. google.golang.org/api/option
// has no constant for it, but passes the type through to the auth libraries,
// which both support it.
const externalAccountAuthorizedUser option.CredentialsType = "external_account_authorized_user"

// credentialsConfig holds the fields of a credentials JSON that decide its
// type and where the auth library sends tokens.
type credentialsConfig struct {
	Type                           string          `json:"type"`
	UniverseDomain                 string          `json:"universe_domain"`
	TokenURI                       string          `json:"token_uri"`
	TokenURL                       string          `json:"token_url"`
	TokenInfoURL                   string          `json:"token_info_url"`
	RevokeURL                      string          `json:"revoke_url"`
	ServiceAccountImpersonationURL string          `json:"service_account_impersonation_url"`
	SourceCredentials              json.RawMessage `json:"source_credentials"`
}

// validateCredentialsJSON checks the credentials JSON from a connection config
// before it reaches the auth library, and returns its credential type.
//
// Only service_account, authorized_user, impersonated_service_account,
// external_account and external_account_authorized_user (a workforce identity
// federation user login, as gcloud writes it) are accepted. Each of them can
// name the URLs the auth
// library sends token requests to, so each must be an https URL on the Google
// service that field is for: otherwise the plugin's host would post to an
// address the config's author picks, an internal one included, and show its
// reply in the query error. An external_account config also names a local file
// or URL the library reads its subject token from and sends to its token_url;
// without this check
// a config's author could make the plugin's host read its own files or
// internal addresses and send what it reads outside Google. Google asks for
// a credential config from an external source to be checked before use:
// https://cloud.google.com/docs/authentication/external/externally-sourced-credentials
func validateCredentialsJSON(data []byte) (option.CredentialsType, error) {
	return validateCredentialsConfig(data, "")
}

// validateCredentialsConfig validates one credentials object; path names
// where it sits (empty at the top, "source_credentials." inside an
// impersonated_service_account config) so an error says which field failed.
func validateCredentialsConfig(data []byte, path string) (option.CredentialsType, error) {
	var c credentialsConfig
	if err := json.Unmarshal(data, &c); err != nil {
		if path == "" {
			return "", errors.New("not a credentials JSON: give the path to a credentials file or the file's JSON contents")
		}
		return "", fmt.Errorf("%s is not a credentials JSON object", strings.TrimSuffix(path, "."))
	}

	switch credType := option.CredentialsType(c.Type); credType {
	case option.ServiceAccount, option.AuthorizedUser:
		// The auth library posts a key's signed token request, or a user's
		// refresh token, to the token_uri the JSON names, or to
		// oauth2.googleapis.com when it names none.
		if err := checkGoogleURL(path+"token_uri", c.TokenURI, oauth2TokenHost); err != nil {
			return "", err
		}
		return credType, nil

	case option.ExternalAccount:
		tokenURL := c.TokenURL
		if tokenURL == "" {
			// With no token_url the auth library falls back to an STS
			// endpoint. Check the one a universe_domain would give, so a
			// library that derives it from that field cannot be pointed
			// elsewhere either.
			universe := c.UniverseDomain
			if universe == "" {
				universe = googleAPIsDomain
			}
			tokenURL = "https://sts." + universe + "/v1/token"
		}
		if err := checkGoogleURL(path+"token_url", tokenURL, stsHost); err != nil {
			return "", err
		}
		if err := checkGoogleURL(path+"token_info_url", c.TokenInfoURL, stsHost); err != nil {
			return "", err
		}
		if err := checkGoogleURL(path+"service_account_impersonation_url", c.ServiceAccountImpersonationURL, iamCredentialsHost); err != nil {
			return "", err
		}
		return credType, nil

	case externalAccountAuthorizedUser:
		// The auth library posts the user's refresh token to token_url, and
		// both libraries refuse a config with none, so there is no default
		// to check. token_info_url and revoke_url are Security Token Service
		// endpoints too.
		if err := checkGoogleURL(path+"token_url", c.TokenURL, stsHost); err != nil {
			return "", err
		}
		if err := checkGoogleURL(path+"token_info_url", c.TokenInfoURL, stsHost); err != nil {
			return "", err
		}
		if err := checkGoogleURL(path+"revoke_url", c.RevokeURL, stsHost); err != nil {
			return "", err
		}
		return credType, nil

	case option.ImpersonatedServiceAccount:
		if err := checkGoogleURL(path+"token_url", c.TokenURL, stsHost); err != nil {
			return "", err
		}
		if err := checkGoogleURL(path+"token_info_url", c.TokenInfoURL, stsHost); err != nil {
			return "", err
		}
		if err := checkGoogleURL(path+"service_account_impersonation_url", c.ServiceAccountImpersonationURL, iamCredentialsHost); err != nil {
			return "", err
		}
		// The source credentials get the token that is then exchanged, so
		// they pass the same check.
		if len(c.SourceCredentials) > 0 && string(c.SourceCredentials) != "null" {
			if _, err := validateCredentialsConfig(c.SourceCredentials, path+"source_credentials."); err != nil {
				return "", err
			}
		}
		return credType, nil

	case "":
		return "", fmt.Errorf("%stype is missing: the credentials JSON must say which type of credential it is", path)

	default:
		return "", fmt.Errorf("%stype %q is not supported: use %s, %s, %s, %s or %s", path, c.Type,
			option.ServiceAccount, option.AuthorizedUser, option.ImpersonatedServiceAccount, option.ExternalAccount,
			externalAccountAuthorizedUser)
	}
}

// checkGoogleURL refuses a URL that is not https on a host of the Google
// service the field is for. An empty value is allowed: the field is optional,
// or the auth library refuses it as missing. The error names the host only,
// never the whole URL, which could carry a secret in its user info or query.
func checkGoogleURL(field, raw string, service *regexp.Regexp) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s is not a valid URL: it must be an https URL on %s", field, googleAPIsDomain)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%s must use https, not %q", field, u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if service.MatchString(host) {
		return nil
	}
	want := "sts.googleapis.com"
	switch service {
	case iamCredentialsHost:
		want = "iamcredentials.googleapis.com"
	case oauth2TokenHost:
		want = "oauth2.googleapis.com"
	}
	return fmt.Errorf("%s host %q is not a Google endpoint for it (such as %s)", field, host, want)
}
