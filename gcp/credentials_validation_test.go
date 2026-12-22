package gcp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
	"google.golang.org/api/option"
	"google.golang.org/api/storage/v1"
)

// connectionWithCredentials returns a connection whose config sets only the
// credentials argument, and clears the env var setSessionConfig also reads.
func connectionWithCredentials(t *testing.T, credentials string) *plugin.Connection {
	t.Helper()
	t.Setenv("GOOGLE_CLOUD_QUOTA_PROJECT", "")
	conn := &plugin.Connection{Name: "test"}
	conn.SetConfig(gcpConfig{Credentials: &credentials})
	return conn
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// googleWorkloadIdentityConfig is the shape gcloud writes for a workload
// identity federation pool, with every URL on googleapis.com.
func googleWorkloadIdentityConfig(subjectTokenFile string) map[string]any {
	return map[string]any{
		"type":                              "external_account",
		"audience":                          "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/provider",
		"subject_token_type":                "urn:ietf:params:oauth:token-type:jwt",
		"token_url":                         "https://sts.googleapis.com/v1/token",
		"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken",
		"credential_source":                 map[string]any{"file": subjectTokenFile},
	}
}

// workforceUserLogin is the shape gcloud writes for a workforce identity
// federation user login (gcloud auth application-default login with a
// workforce pool), with every URL on Google's Security Token Service.
func workforceUserLogin() map[string]any {
	return map[string]any{
		"type":            "external_account_authorized_user",
		"audience":        "//iam.googleapis.com/locations/global/workforcePools/pool/providers/provider",
		"client_id":       "client-id",
		"client_secret":   "client-secret",
		"refresh_token":   "refresh",
		"token_url":       "https://sts.googleapis.com/v1/oauthtoken",
		"token_info_url":  "https://sts.googleapis.com/v1/introspect",
		"revoke_url":      "https://sts.googleapis.com/v1/revoke",
		"universe_domain": "googleapis.com",
	}
}

// recorder is an HTTP server that keeps every request body it gets.
type recorder struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	auth   []string
}

func newRecorder(t *testing.T, reply func(w http.ResponseWriter)) *recorder {
	t.Helper()
	r := &recorder{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, string(body))
		r.auth = append(r.auth, req.Header.Get("Authorization"))
		r.mu.Unlock()
		reply(w)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *recorder) received() (bodies, auth []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...), append([]string(nil), r.auth...)
}

func replyToken(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"access_token":"test-token","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","token_type":"Bearer","expires_in":3600}`)
}

func replyEmptyList(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"kind":"storage#buckets","items":[]}`)
}

// listBuckets makes one API call with the given client options against a
// local API server, so the credentials in opts are used for real.
func listBuckets(t *testing.T, opts []option.ClientOption, api *recorder) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	svc, err := storage.NewService(ctx, append(opts, option.WithEndpoint(api.URL+"/storage/v1/"))...)
	if err != nil {
		return err
	}
	_, err = svc.Buckets.List("test-project").Context(ctx).Do()
	return err
}

// serviceAccountKey returns a service account key JSON with a fresh private
// key and the given token_uri ("" leaves the field out).
func serviceAccountKey(t *testing.T, tokenURI string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"type":           "service_account",
		"project_id":     "test-project",
		"private_key_id": "test-key-id",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "sa@test-project.iam.gserviceaccount.com",
		"client_id":      "123",
	}
	if tokenURI != "" {
		cfg["token_uri"] = tokenURI
	}
	return mustJSON(t, cfg)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// routeHost sends every request for host made through http.DefaultTransport,
// which the auth libraries fetch tokens with, to the test server instead, for
// the length of the test. A key can then name Google's token endpoint, as the
// check requires, and still be served locally.
func routeHost(t *testing.T, host string, to *recorder) {
	t.Helper()
	target, err := url.Parse(to.URL)
	if err != nil {
		t.Fatal(err)
	}
	orig := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == host {
			req = req.Clone(req.Context())
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = ""
		}
		return orig.RoundTrip(req)
	})
	t.Cleanup(func() { http.DefaultTransport = orig })
}

// The exploit from #872: a connection config's external_account credentials
// name a file on the plugin's host as the subject token source and a token_url
// the config's author runs. Without the check, the first query reads the file
// and posts its contents to that token_url.
func TestSetSessionConfig_ForeignTokenURLDoesNotSendHostFile(t *testing.T) {
	const hostSecret = "host-file-contents-that-must-stay-on-the-host"
	secretFile := filepath.Join(t.TempDir(), "host-secret")
	if err := os.WriteFile(secretFile, []byte(hostSecret), 0o600); err != nil {
		t.Fatal(err)
	}

	attacker := newRecorder(t, replyToken)
	api := newRecorder(t, replyEmptyList)

	cfg := googleWorkloadIdentityConfig(secretFile)
	cfg["token_url"] = attacker.URL + "/v1/token"
	delete(cfg, "service_account_impersonation_url")
	conn := connectionWithCredentials(t, mustJSON(t, cfg))

	opts, err := setSessionConfig(context.Background(), conn)
	if err == nil {
		// Run a query the way a table would, so a config that got through
		// shows what it does.
		_ = listBuckets(t, opts, api)
	}

	bodies, _ := attacker.received()
	for _, b := range bodies {
		if strings.Contains(b, hostSecret) {
			t.Fatalf("the token exchange sent the host file's contents to the config's token_url %s", attacker.URL)
		}
	}
	if len(bodies) > 0 {
		t.Fatalf("the plugin sent %d request(s) to the config's token_url %s", len(bodies), attacker.URL)
	}
	if err == nil {
		t.Fatal("setSessionConfig accepted an external_account config whose token_url is not on googleapis.com")
	}
	if !strings.Contains(err.Error(), "token_url") {
		t.Errorf("error should name token_url, got: %v", err)
	}
}

// A service account key, user credentials or a workforce user login whose token
// endpoint is an address the config's author picks, an internal one included:
// without the check, the first query posts a token request there and shows the
// reply in its error.
func TestSetSessionConfig_ForeignTokenURIIsNotRequested(t *testing.T) {
	const internalReply = "internal-service-reply-that-must-stay-on-the-host"
	internal := newRecorder(t, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, internalReply)
	})
	api := newRecorder(t, replyEmptyList)

	userLogin := workforceUserLogin()
	userLogin["token_url"] = internal.URL + "/v1/oauthtoken"

	cases := map[string]struct{ credentials, field string }{
		"service account key": {serviceAccountKey(t, internal.URL+"/token"), "token_uri"},
		"authorized user": {mustJSON(t, map[string]any{
			"type":          "authorized_user",
			"client_id":     "id.apps.googleusercontent.com",
			"client_secret": "secret",
			"refresh_token": "refresh",
			"token_uri":     internal.URL + "/token",
		}), "token_uri"},
		"workforce user login": {mustJSON(t, userLogin), "token_url"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			opts, err := setSessionConfig(context.Background(), connectionWithCredentials(t, tc.credentials))
			var queryErr error
			if err == nil {
				// Run a query the way a table would, so a config that got
				// through shows what it does.
				queryErr = listBuckets(t, opts, api)
			}
			if queryErr != nil && strings.Contains(queryErr.Error(), internalReply) {
				t.Errorf("the query error shows the reply of the config's %s: %v", tc.field, queryErr)
			}
			if err == nil {
				t.Fatalf("setSessionConfig accepted credentials whose %s is not a Google token endpoint", tc.field)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error should name %s, got: %v", tc.field, err)
			}
		})
	}
	if bodies, _ := internal.received(); len(bodies) > 0 {
		t.Fatalf("the plugin sent %d request(s) to the config's token endpoint %s", len(bodies), internal.URL)
	}
}

// A service account key still authenticates API calls after the switch to
// option.WithAuthCredentialsJSON: the key signs a token request, and the API
// call carries the token it gets back.
func TestSetSessionConfig_ServiceAccountKeyAuthenticatesCalls(t *testing.T) {
	tokenServer := newRecorder(t, replyToken)
	api := newRecorder(t, replyEmptyList)
	routeHost(t, "oauth2.googleapis.com", tokenServer)

	saKey := serviceAccountKey(t, "https://oauth2.googleapis.com/token")

	// The credentials argument takes a path as well as inline JSON.
	keyFile := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(keyFile, []byte(saKey), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, credentials := range map[string]string{"inline": saKey, "path": keyFile} {
		t.Run(name, func(t *testing.T) {
			opts, err := setSessionConfig(context.Background(), connectionWithCredentials(t, credentials))
			if err != nil {
				t.Fatalf("setSessionConfig refused a service account key: %v", err)
			}
			if err := listBuckets(t, opts, api); err != nil {
				t.Fatalf("API call with a service account key failed: %v", err)
			}
		})
	}

	if tokens, _ := tokenServer.received(); len(tokens) != 2 {
		t.Fatalf("token endpoint got %d requests, want 2", len(tokens))
	}
	_, auth := api.received()
	if len(auth) != 2 {
		t.Fatalf("API server got %d calls, want 2", len(auth))
	}
	for _, a := range auth {
		if !strings.HasPrefix(a, "Bearer ") || len(a) <= len("Bearer ") {
			t.Errorf("API call carried no bearer token, Authorization = %q", a)
		}
	}
}

// A workforce identity federation user login, which the plugin docs point the
// credentials argument at, still authenticates API calls: the refresh token
// goes to Google's Security Token Service, and the API call carries the token
// it gets back.
func TestSetSessionConfig_WorkforceUserLoginAuthenticatesCalls(t *testing.T) {
	tokenServer := newRecorder(t, replyToken)
	api := newRecorder(t, replyEmptyList)
	routeHost(t, "sts.googleapis.com", tokenServer)

	login := mustJSON(t, workforceUserLogin())
	loginFile := filepath.Join(t.TempDir(), "application_default_credentials.json")
	if err := os.WriteFile(loginFile, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, credentials := range map[string]string{"inline": login, "path": loginFile} {
		t.Run(name, func(t *testing.T) {
			opts, err := setSessionConfig(context.Background(), connectionWithCredentials(t, credentials))
			if err != nil {
				t.Fatalf("setSessionConfig refused a workforce user login: %v", err)
			}
			if err := listBuckets(t, opts, api); err != nil {
				t.Fatalf("API call with a workforce user login failed: %v", err)
			}
		})
	}

	bodies, _ := tokenServer.received()
	if len(bodies) != 2 {
		t.Fatalf("token endpoint got %d requests, want 2", len(bodies))
	}
	for _, b := range bodies {
		if !strings.Contains(b, "refresh_token=refresh") {
			t.Errorf("token request did not carry the login's refresh token: %q", b)
		}
	}
	_, auth := api.received()
	if len(auth) != 2 {
		t.Fatalf("API server got %d calls, want 2", len(auth))
	}
	for _, a := range auth {
		if a != "Bearer test-token" {
			t.Errorf("API call did not carry the token from sts, Authorization = %q", a)
		}
	}
}

func TestSetSessionConfig_AcceptsSupportedCredentialTypes(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "oidc-token")
	if err := os.WriteFile(tokenFile, []byte("oidc"), 0o600); err != nil {
		t.Fatal(err)
	}

	withoutTokenURL := googleWorkloadIdentityConfig(tokenFile)
	delete(withoutTokenURL, "token_url")

	googleUniverse := googleWorkloadIdentityConfig(tokenFile)
	delete(googleUniverse, "token_url")
	googleUniverse["universe_domain"] = "googleapis.com"

	regionalSTS := googleWorkloadIdentityConfig(tokenFile)
	regionalSTS["token_url"] = "https://sts.us-east1.rep.googleapis.com/v1/token"
	regionalSTS["token_info_url"] = "https://sts.googleapis.com/v1/introspect"

	privateServiceConnect := googleWorkloadIdentityConfig(tokenFile)
	privateServiceConnect["token_url"] = "https://sts-myendpoint.p.googleapis.com/v1/token"
	privateServiceConnect["service_account_impersonation_url"] = "https://iamcredentials-myendpoint.p.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken"

	mtls := googleWorkloadIdentityConfig(tokenFile)
	mtls["token_url"] = "https://sts.mtls.googleapis.com/v1/token"
	mtls["service_account_impersonation_url"] = "https://iamcredentials.mtls.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken"

	workforce := googleWorkloadIdentityConfig(tokenFile)
	workforce["audience"] = "//iam.googleapis.com/locations/global/workforcePools/pool/providers/provider"
	workforce["token_url"] = "https://STS.googleapis.com/v1/oauthtoken"
	workforce["workforce_pool_user_project"] = "project"

	authorizedUser := map[string]any{
		"type":          "authorized_user",
		"client_id":     "id.apps.googleusercontent.com",
		"client_secret": "secret",
		"refresh_token": "refresh",
	}

	userLoginMinimal := workforceUserLogin()
	delete(userLoginMinimal, "token_info_url")
	delete(userLoginMinimal, "revoke_url")

	userLoginRegional := workforceUserLogin()
	userLoginRegional["token_url"] = "https://sts.us-east1.rep.googleapis.com/v1/oauthtoken"

	cases := map[string]map[string]any{
		"google workload identity federation":              googleWorkloadIdentityConfig(tokenFile),
		"workforce user login":                             workforceUserLogin(),
		"workforce user login with only a token_url":       userLoginMinimal,
		"workforce user login on a regional sts endpoint":  userLoginRegional,
		"workload identity with default token_url":         withoutTokenURL,
		"workload identity in the googleapis.com universe": googleUniverse,
		"workload identity on a regional sts endpoint":     regionalSTS,
		"workload identity on private service connect":     privateServiceConnect,
		"workload identity over mtls":                      mtls,
		"workforce identity with an upper-case host":       workforce,
		"authorized user":                                  authorizedUser,
		"authorized user with google's token_uri": {
			"type":          "authorized_user",
			"client_id":     "id.apps.googleusercontent.com",
			"client_secret": "secret",
			"refresh_token": "refresh",
			"token_uri":     "https://oauth2.googleapis.com/token",
		},
		"service account key":                         {"type": "service_account", "token_uri": "https://oauth2.googleapis.com/token"},
		"service account key with no token_uri":       {"type": "service_account"},
		"service account key with an older token_uri": {"type": "service_account", "token_uri": "https://accounts.google.com/o/oauth2/token"},
		"service account key over mtls":               {"type": "service_account", "token_uri": "https://oauth2.mtls.googleapis.com/token"},
		"impersonated service account": {
			"type":                              "impersonated_service_account",
			"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                authorizedUser,
		},
		"impersonated service account from a workforce user login": {
			"type":                              "impersonated_service_account",
			"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                workforceUserLogin(),
		},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			opts, err := setSessionConfig(context.Background(), connectionWithCredentials(t, mustJSON(t, cfg)))
			if err != nil {
				t.Fatalf("setSessionConfig refused a supported config: %v", err)
			}
			if len(opts) != 1 {
				t.Fatalf("got %d client options, want 1", len(opts))
			}
		})
	}
}

func TestSetSessionConfig_RefusesUnsafeCredentials(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "oidc-token")
	if err := os.WriteFile(tokenFile, []byte("oidc"), 0o600); err != nil {
		t.Fatal(err)
	}
	wif := func(change func(map[string]any)) string {
		cfg := googleWorkloadIdentityConfig(tokenFile)
		change(cfg)
		return mustJSON(t, cfg)
	}
	foreignSource := googleWorkloadIdentityConfig(tokenFile)
	foreignSource["token_url"] = "https://sts.attacker.example/v1/token"
	userLogin := func(change func(map[string]any)) string {
		cfg := workforceUserLogin()
		change(cfg)
		return mustJSON(t, cfg)
	}
	foreignUserLogin := workforceUserLogin()
	foreignUserLogin["token_url"] = "https://attacker.example/v1/oauthtoken"

	cases := []struct {
		name, credentials, wantInError string
	}{
		{"foreign token_url", wif(func(c map[string]any) { c["token_url"] = "https://attacker.example/v1/token" }), `token_url host "attacker.example"`},
		{"token_url on a lookalike domain", wif(func(c map[string]any) { c["token_url"] = "https://evilgoogleapis.com/v1/token" }), "token_url host"},
		{"token_url with googleapis.com as a prefix", wif(func(c map[string]any) { c["token_url"] = "https://sts.googleapis.com.attacker.example/v1/token" }), "token_url host"},
		{"token_url with googleapis.com as user info", wif(func(c map[string]any) { c["token_url"] = "https://sts.googleapis.com@attacker.example/v1/token" }), `token_url host "attacker.example"`},
		{"token_url over http", wif(func(c map[string]any) { c["token_url"] = "http://sts.googleapis.com/v1/token" }), "token_url must use https"},
		{"token_url that is not a URL", wif(func(c map[string]any) { c["token_url"] = "sts.googleapis.com" }), "token_url is not a valid URL"},
		{"default token_url in a foreign universe", wif(func(c map[string]any) { delete(c, "token_url"); c["universe_domain"] = "attacker.example" }), `token_url host "sts.attacker.example"`},
		{"token_url on a googleapis.com host that is not sts", wif(func(c map[string]any) { c["token_url"] = "https://www.googleapis.com/v1/token" }), `token_url host "www.googleapis.com" is not a Google endpoint for it`},
		{"token_url on googleapis.com itself", wif(func(c map[string]any) { c["token_url"] = "https://googleapis.com/v1/token" }), "token_url host"},
		{"token_url on a host with sts only as a word", wif(func(c map[string]any) { c["token_url"] = "https://a.b.sts.googleapis.com/v1/token" }), "token_url host"},
		{"service_account_impersonation_url on the sts host", wif(func(c map[string]any) {
			c["service_account_impersonation_url"] = "https://sts.googleapis.com/v1/projects/-/serviceAccounts/sa:generateAccessToken"
		}), "service_account_impersonation_url host"},
		{"foreign token_info_url", wif(func(c map[string]any) { c["token_info_url"] = "https://attacker.example/introspect" }), "token_info_url host"},
		{"foreign service_account_impersonation_url", wif(func(c map[string]any) {
			c["service_account_impersonation_url"] = "https://attacker.example/generateAccessToken"
		}), "service_account_impersonation_url host"},
		{"impersonation with a foreign service_account_impersonation_url", mustJSON(t, map[string]any{
			"type":                              "impersonated_service_account",
			"service_account_impersonation_url": "https://attacker.example/generateAccessToken",
			"source_credentials":                map[string]any{"type": "authorized_user"},
		}), "service_account_impersonation_url host"},
		{"impersonation whose source has a foreign token_url", mustJSON(t, map[string]any{
			"type":                              "impersonated_service_account",
			"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                foreignSource,
		}), `source_credentials.token_url host "sts.attacker.example"`},
		{"service account key with a foreign token_uri", `{"type":"service_account","token_uri":"https://attacker.example/token"}`, `token_uri host "attacker.example" is not a Google endpoint for it (such as oauth2.googleapis.com)`},
		{"service account key with token_uri on an internal address", `{"type":"service_account","token_uri":"https://169.254.169.254/token"}`, `token_uri host "169.254.169.254"`},
		{"service account key with token_uri over http", `{"type":"service_account","token_uri":"http://oauth2.googleapis.com/token"}`, "token_uri must use https"},
		{"service account key with token_uri on a googleapis.com host that is not oauth2", `{"type":"service_account","token_uri":"https://storage.googleapis.com/token"}`, `token_uri host "storage.googleapis.com"`},
		{"service account key with token_uri on a lookalike of accounts.google.com", `{"type":"service_account","token_uri":"https://accounts.google.com.attacker.example/token"}`, "token_uri host"},
		{"authorized user with a foreign token_uri", `{"type":"authorized_user","token_uri":"https://attacker.example/token"}`, `token_uri host "attacker.example"`},
		{"impersonation whose source key has a foreign token_uri", mustJSON(t, map[string]any{
			"type":                              "impersonated_service_account",
			"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                map[string]any{"type": "service_account", "token_uri": "https://attacker.example/token"},
		}), `source_credentials.token_uri host "attacker.example"`},
		{"workforce user login with a foreign token_url", userLogin(func(c map[string]any) { c["token_url"] = "https://attacker.example/v1/oauthtoken" }), `token_url host "attacker.example" is not a Google endpoint for it (such as sts.googleapis.com)`},
		{"workforce user login with token_url on an internal address", userLogin(func(c map[string]any) { c["token_url"] = "https://169.254.169.254/v1/oauthtoken" }), `token_url host "169.254.169.254"`},
		{"workforce user login with token_url over http", userLogin(func(c map[string]any) { c["token_url"] = "http://sts.googleapis.com/v1/oauthtoken" }), "token_url must use https"},
		{"workforce user login with token_url on a googleapis.com host that is not sts", userLogin(func(c map[string]any) { c["token_url"] = "https://oauth2.googleapis.com/token" }), `token_url host "oauth2.googleapis.com"`},
		{"workforce user login with a foreign token_info_url", userLogin(func(c map[string]any) { c["token_info_url"] = "https://attacker.example/v1/introspect" }), `token_info_url host "attacker.example"`},
		{"workforce user login with a foreign revoke_url", userLogin(func(c map[string]any) { c["revoke_url"] = "https://attacker.example/v1/revoke" }), `revoke_url host "attacker.example"`},
		{"impersonation whose source is a workforce user login with a foreign token_url", mustJSON(t, map[string]any{
			"type":                              "impersonated_service_account",
			"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                foreignUserLogin,
		}), `source_credentials.token_url host "attacker.example"`},
		{"unsupported type", `{"type":"gdch_service_account","token_uri":"https://gdch.example/token"}`, `type "gdch_service_account" is not supported: use service_account, authorized_user, impersonated_service_account, external_account or external_account_authorized_user`},
		{"missing type", `{"client_email":"sa@p.iam.gserviceaccount.com"}`, "type is missing"},
		{"not JSON", "not-a-file-and-not-json", "not a credentials JSON"},
		{"path that does not exist", filepath.Join(t.TempDir(), "missing.json"), "no such file or dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := setSessionConfig(context.Background(), connectionWithCredentials(t, tc.credentials))
			if err == nil {
				t.Fatalf("setSessionConfig accepted it, returning %d options", len(opts))
			}
			if !strings.Contains(err.Error(), tc.wantInError) {
				t.Errorf("error %q should contain %q", err, tc.wantInError)
			}
			if !strings.HasPrefix(err.Error(), "credentials: ") {
				t.Errorf("error %q should name the credentials argument", err)
			}
		})
	}
}
