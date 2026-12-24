package testhelper

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/terratest/modules/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefreshGitAppToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "))
		switch r.URL.Path {
		case "/api/v3/app/installations":
			_, _ = w.Write([]byte(`[{"id":456}]`))
		case "/api/v3/app/installations/456/access_tokens":
			calls++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"new-token"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// installation ID is not set, so it is looked up
	t.Setenv("ghe-app-id", "123")
	t.Setenv("ghe-app-private-key", keyPEM)
	t.Setenv("git-url", server.URL)
	t.Setenv("GIT_TOKEN", "old-token")

	options := &TestOptions{Testing: t, TerraformOptions: &terraform.Options{}}

	// first call mints a token
	options.refreshGitAppToken()
	assert.Equal(t, 1, calls)
	assert.Equal(t, "new-token", options.TerraformOptions.EnvVars["GIT_TOKEN"])
	assert.Contains(t, options.TerraformOptions.EnvVars["GIT_CONFIG_KEY_0"], "x-access-token:new-token@")
	assert.Equal(t, "1", options.TerraformOptions.EnvVars["GIT_CONFIG_COUNT"])

	// recent token is not refreshed
	options.refreshGitAppToken()
	assert.Equal(t, 1, calls)

	// old token is refreshed
	options.gitTokenRefreshedAt = time.Now().Add(-gitTokenMaxAge - time.Minute)
	options.refreshGitAppToken()
	assert.Equal(t, 2, calls)
}

func TestRefreshGitAppTokenNotConfigured(t *testing.T) {
	t.Setenv("ghe-app-id", "")
	t.Setenv("GIT_TOKEN", "old-token")
	options := &TestOptions{Testing: t, TerraformOptions: &terraform.Options{}}
	options.refreshGitAppToken()
	assert.Nil(t, options.TerraformOptions.EnvVars)
	assert.True(t, options.gitTokenRefreshedAt.IsZero())
}

func TestGitHostAndAPIURL(t *testing.T) {
	host, api, err := gitHostAndAPIURL("github.ibm.com")
	assert.NoError(t, err)
	assert.Equal(t, "github.ibm.com", host)
	assert.Equal(t, "https://github.ibm.com/api/v3", api)

	host, api, err = gitHostAndAPIURL("github.com")
	assert.NoError(t, err)
	assert.Equal(t, "github.com", host)
	assert.Equal(t, "https://api.github.com", api)

	_, _, err = gitHostAndAPIURL("ftp://github.ibm.com")
	assert.Error(t, err)
}
