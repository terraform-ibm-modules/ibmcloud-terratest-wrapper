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
	"strconv"
	"strings"
	"time"

	"github.com/gruntwork-io/terratest/modules/logger"
)

var gitAppInstallationIDPattern = regexp.MustCompile(`^[0-9]+$`)

const (
	// Environment variables used to mint a GitHub App installation token.
	gitAppIDEnvVar         = "ghe-app-id"
	gitAppPrivateKeyEnvVar = "ghe-app-private-key" // PEM contents of the GitHub App private key
	gitURLEnvVar           = "git-url"             // git host, e.g. github.ibm.com

	// Optional. If not set the installation is looked up using the GitHub App (the app must have a single installation).
	gitAppInstallationIDEnvVar = "GIT_APP_INSTALLATION_ID"

	// GitHub App installation tokens expire after 1 hour, refresh well before that.
	gitTokenMaxAge = 50 * time.Minute
)

// refreshGitAppToken mints a new GitHub App installation token when ghe-app-id, ghe-app-private-key and git-url
// are all set and the current token is older than gitTokenMaxAge (or has not been minted yet).
// The new token is exported as GIT_TOKEN and a git URL rewrite is passed to terraform (via GIT_CONFIG_* env vars)
// so that module downloads during `terraform init` authenticate with it.
// This is a no-op if the GitHub App variables are not set. Failures are logged and the existing token is left in place.
func (options *TestOptions) refreshGitAppToken() {
	appID := os.Getenv(gitAppIDEnvVar)
	privateKey := os.Getenv(gitAppPrivateKeyEnvVar)
	gitURL := os.Getenv(gitURLEnvVar)
	if appID == "" || privateKey == "" || gitURL == "" {
		return
	}
	if !options.gitTokenRefreshedAt.IsZero() && time.Since(options.gitTokenRefreshedAt) < gitTokenMaxAge {
		return
	}

	host, apiURL, err := gitHostAndAPIURL(gitURL)
	if err != nil {
		logger.Log(options.Testing, "Failed to refresh git token using GitHub App:", err)
		return
	}

	token, err := generateGitAppInstallationToken(apiURL, appID, os.Getenv(gitAppInstallationIDEnvVar), privateKey)
	if err != nil {
		logger.Log(options.Testing, "Failed to refresh git token using GitHub App:", err)
		return
	}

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

// gitHostAndAPIURL returns the git host and the GitHub API URL for the git-url value, which is a host such as
// github.ibm.com (a full https URL is also accepted).
// github.com -> api.github.com, any other host (GitHub Enterprise) -> https://<host>/api/v3
func gitHostAndAPIURL(gitURL string) (host, apiURL string, err error) {
	if !strings.Contains(gitURL, "://") {
		gitURL = "https://" + gitURL
	}
	u, err := url.Parse(gitURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", "", fmt.Errorf("invalid %s: must be a host name or http(s) URL", gitURLEnvVar)
	}
	if u.Host == "github.com" {
		return u.Host, "https://api.github.com", nil
	}
	return u.Host, u.Scheme + "://" + u.Host + "/api/v3", nil
}

// gitAppRequest sends a request to the GitHub API authenticated with the app JWT and decodes the JSON response into out.
func gitAppRequest(method, endpoint, jwt string, wantStatus int, out interface{}) error {
	// #nosec G704 -- false positive: endpoint is built from the validated git-url host and a numeric installation ID
	req, err := http.NewRequest(method, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")

	client := &http.Client{
		Timeout: 30 * time.Second,
		// never follow redirects, so the JWT is only ever sent to the configured host
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// #nosec G704 -- false positive: see above
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != wantStatus {
		return fmt.Errorf("unexpected status %d from %s %s", resp.StatusCode, method, req.URL.Path)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// generateGitAppInstallationToken signs a JWT with the GitHub App private key and exchanges it for an installation token.
// If installationID is empty, the app's installation is looked up (the app must have exactly one).
func generateGitAppInstallationToken(apiURL, appID, installationID, privateKeyPEM string) (string, error) {
	jwt, err := createGitAppJWT(appID, privateKeyPEM, time.Now())
	if err != nil {
		return "", err
	}

	base, err := url.Parse(apiURL)
	if err != nil {
		return "", err
	}

	if installationID == "" {
		var installations []struct {
			ID int64 `json:"id"`
		}
		if err := gitAppRequest(http.MethodGet, base.JoinPath("app", "installations").String(), jwt, http.StatusOK, &installations); err != nil {
			return "", err
		}
		if len(installations) != 1 {
			return "", fmt.Errorf("found %d installations for the GitHub App, set %s to choose one", len(installations), gitAppInstallationIDEnvVar)
		}
		installationID = strconv.FormatInt(installations[0].ID, 10)
	}
	if !gitAppInstallationIDPattern.MatchString(installationID) {
		return "", fmt.Errorf("invalid %s: must be numeric", gitAppInstallationIDEnvVar)
	}

	var body struct {
		Token string `json:"token"`
	}
	if err := gitAppRequest(http.MethodPost, base.JoinPath("app", "installations", installationID, "access_tokens").String(), jwt, http.StatusCreated, &body); err != nil {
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
