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

func TestCreateGitAppJWTRejectsSmallKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	_, err = createGitAppJWT("123", keyPEM, time.Now())
	assert.ErrorContains(t, err, "RSA 4096 is required")
}

func TestRefreshGitAppToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "/app/installations/456/access_tokens", r.URL.Path)
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"new-token"}`))
	}))
	defer server.Close()

	t.Setenv("GIT_APP_ID", "123")
	t.Setenv("GIT_APP_INSTALLATION_ID", "456")
	t.Setenv("GIT_APP_PRIVATE_KEY", keyPEM)
	t.Setenv("GIT_API_URL", server.URL)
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
	t.Setenv("GIT_APP_ID", "")
	t.Setenv("GIT_TOKEN", "old-token")
	options := &TestOptions{Testing: t, TerraformOptions: &terraform.Options{}}
	options.refreshGitAppToken()
	assert.Nil(t, options.TerraformOptions.EnvVars)
	assert.True(t, options.gitTokenRefreshedAt.IsZero())
}

func TestGitHostFromAPIURL(t *testing.T) {
	assert.Equal(t, "github.com", gitHostFromAPIURL("https://api.github.com"))
	assert.Equal(t, "github.ibm.com", gitHostFromAPIURL("https://github.ibm.com/api/v3"))
}
