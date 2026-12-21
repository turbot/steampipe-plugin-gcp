package gcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iancoleman/strcase"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
)

// The column reads SslPolicy.PostQuantumKeyExchange through the plugin's
// default FromCamel transform, for global and regional policies.
func TestComputeSslPolicyPostQuantumKeyExchange(t *testing.T) {
	var col bool
	for _, c := range tableGcpComputeSslPolicy(context.Background()).Columns {
		if c.Name == "post_quantum_key_exchange" {
			col = true
			if c.Transform != nil {
				t.Fatalf("expected the default FromCamel transform")
			}
		}
	}
	if !col {
		t.Fatal("post_quantum_key_exchange column missing")
	}
	if got := strcase.ToCamel("post_quantum_key_exchange"); got != "PostQuantumKeyExchange" {
		t.Fatalf("FromCamel field = %q", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/p/global/sslPolicies/g":
			_, _ = w.Write([]byte(`{"name":"g","selfLink":"https://www.googleapis.com/compute/v1/projects/p/global/sslPolicies/g","postQuantumKeyExchange":"DEFERRED"}`))
		case "/projects/p/regions/us-east1/sslPolicies/r":
			_, _ = w.Write([]byte(`{"name":"r","selfLink":"https://www.googleapis.com/compute/v1/projects/p/regions/us-east1/sslPolicies/r","postQuantumKeyExchange":"ENABLED"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	svc, err := compute.NewService(ctx, option.WithEndpoint(srv.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}

	global, err := svc.SslPolicies.Get("p", "g").Do()
	if err != nil {
		t.Fatal(err)
	}
	regional, err := svc.RegionSslPolicies.Get("p", "us-east1", "r").Do()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		policy   *compute.SslPolicy
		location string
		want     string
	}{{global, "global", "DEFERRED"}, {regional, "us-east1", "ENABLED"}} {
		if got := extractLocationFromSelfLink(tc.policy.SelfLink); got != tc.location {
			t.Errorf("location = %q, want %q", got, tc.location)
		}
		if tc.policy.PostQuantumKeyExchange != tc.want {
			t.Errorf("%s: PostQuantumKeyExchange = %q, want %q", tc.location, tc.policy.PostQuantumKeyExchange, tc.want)
		}
	}
}
