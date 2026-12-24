package testhelper

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/gruntwork-io/terratest/modules/logger"
)

var gitAppInstallationIDPattern = regexp.MustCompile(`^[0-9]+$`)

const (
	// Environment variables used to mint a GitHub App installation token.
	gitAppIDEnvVar             = "GIT_APP_ID"
	gitAppInstallationIDEnvVar = "GIT_APP_INSTALLATION_ID"
	gitAppPrivateKeyEnvVar     = "GIT_APP_PRIVATE_KEY" // PEM contents of the GitHub App private key
	gitAPIURLEnvVar            = "GIT_API_URL"         // optional, defaults to https://api.github.com (GHE: https://<host>/api/v3)

	defaultGitAPIURL = "https://api.github.com"

	// Minimum RSA key size accepted for signing the GitHub App JWT.
	gitAppMinKeyBits = 4096

	// GitHub App installation tokens expire after 1 hour, refresh well before that.
	gitTokenMaxAge = 50 * time.Minute
)

// refreshGitAppToken mints a new GitHub App installation token when GIT_APP_ID, GIT_APP_INSTALLATION_ID and
// GIT_APP_PRIVATE_KEY are all set and the current token is older than gitTokenMaxAge (or has not been minted yet).
// The new token is exported as GIT_TOKEN and a git URL rewrite is passed to terraform (via GIT_CONFIG_* env vars)
// so that module downloads during `terraform init` authenticate with it.
// This is a no-op if the GitHub App variables are not set. Failures are logged and the existing token is left in place.
func (options *TestOptions) refreshGitAppToken() {
	appID := os.Getenv(gitAppIDEnvVar)
	installationID := os.Getenv(gitAppInstallationIDEnvVar)
	privateKey := os.Getenv(gitAppPrivateKeyEnvVar)
	if appID == "" || installationID == "" || privateKey == "" {
		return
	}
	if !options.gitTokenRefreshedAt.IsZero() && time.Since(options.gitTokenRefreshedAt) < gitTokenMaxAge {
		return
	}

	apiURL := os.Getenv(gitAPIURLEnvVar)
	if apiURL == "" {
		apiURL = defaultGitAPIURL
	}

	token, err := generateGitAppInstallationToken(apiURL, appID, installationID, privateKey)
	if err != nil {
		logger.Log(options.Testing, "Failed to refresh git token using GitHub App:", err)
		return
	}

	host := gitHostFromAPIURL(apiURL)
	os.Setenv("GIT_TOKEN", token)
	if options.TerraformOptions != nil {
		if options.TerraformOptions.EnvVars == nil {
			options.TerraformOptions.EnvVars = map[string]string{}
		}
		options.TerraformOptions.EnvVars["GIT_TOKEN"] = token
		options.TerraformOptions.EnvVars["GIT_CONFIG_COUNT"] = "1"
		options.TerraformOptions.EnvVars["GIT_CONFIG_KEY_0"] = fmt.Sprintf("url.https://x-access-token:%s@%s/.insteadOf", token, host)
		options.TerraformOptions.EnvVars["GIT_CONFIG_VALUE_0"] = fmt.Sprintf("https://%s/", host)
	}
	options.gitTokenRefreshedAt = time.Now()
	logger.Log(options.Testing, "Refreshed git token using GitHub App for host:", host)
}

// gitHostFromAPIURL returns the git host for a GitHub API URL, e.g. https://api.github.com -> github.com,
// https://github.ibm.com/api/v3 -> github.ibm.com
func gitHostFromAPIURL(apiURL string) string {
	u, err := url.Parse(apiURL)
	if err != nil || u.Host == "" {
		return "github.com"
	}
	return strings.TrimPrefix(u.Host, "api.")
}

// generateGitAppInstallationToken signs a JWT with the GitHub App private key and exchanges it for an installation token.
func generateGitAppInstallationToken(apiURL, appID, installationID, privateKeyPEM string) (string, error) {
	jwt, err := createGitAppJWT(appID, privateKeyPEM, time.Now())
	if err != nil {
		return "", err
	}

	// Validate the operator supplied inputs that make up the request URL.
	base, err := url.Parse(apiURL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return "", fmt.Errorf("invalid %s: must be an http(s) URL with a host", gitAPIURLEnvVar)
	}
	if !gitAppInstallationIDPattern.MatchString(installationID) {
		return "", fmt.Errorf("invalid %s: must be numeric", gitAppInstallationIDEnvVar)
	}

	endpoint := base.JoinPath("app", "installations", installationID, "access_tokens").String()
	// #nosec G704 -- false positive: URL is built from validated, operator supplied configuration (scheme/host checked, numeric installation ID)
	req, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")

	client := &http.Client{
		Timeout: 30 * time.Second,
		// never follow redirects, so the JWT is only ever sent to the configured host
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// #nosec G704 -- false positive: see validation above
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("unexpected status %d requesting installation token", resp.StatusCode)
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if body.Token == "" {
		return "", errors.New("empty installation token in response")
	}
	return body.Token, nil
}

// createGitAppJWT creates an RS256 signed JWT as required by GitHub to authenticate as a GitHub App.
func createGitAppJWT(appID, privateKeyPEM string, now time.Time) (string, error) {
	block, _ := pem.Decode([]byte(privateKeyPEM))
	if block == nil {
		return "", errors.New("failed to decode GitHub App private key PEM")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("GitHub App private key is not an RSA key")
		}
		key = rsaKey
	} else {
		return "", fmt.Errorf("failed to parse GitHub App private key: %w", err)
	}
	if key.N.BitLen() < gitAppMinKeyBits {
		return "", fmt.Errorf("GitHub App private key is %d bits, RSA %d is required", key.N.BitLen(), gitAppMinKeyBits)
	}

	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]interface{}{
		"iat": now.Add(-60 * time.Second).Unix(), // allow for clock drift
		"exp": now.Add(9 * time.Minute).Unix(),   // GitHub maximum is 10 minutes
		"iss": appID,
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + enc.EncodeToString(claims)

	hash := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}
