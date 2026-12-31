package gitref

import (
	"strings"
	"testing"
)

func TestValidateRepositoryRejectsOnlyEmbeddedCredentials(t *testing.T) {
	t.Parallel()
	for _, repository := range []string{
		"https://example.test/skills.git",
		"git@github.com:org/skills.git",
		"ssh://git@example.test/org/skills.git",
		"git://git@example.test/org/skills.git",
		"/local/path/to/skills.git",
		"file:///local/skills.git",
		"https://${AL_SKILLS_TOKEN}@example.test/skills.git",
		"https://oauth2:${AL_SKILLS_TOKEN}@example.test/skills.git",
		"https://${AL_SKILLS_USER}:${AL_SKILLS_TOKEN}@example.test/skills.git",
		"https://${AL_SKILLS_HOST}/skills.git",
		"${AL_SKILLS_REPOSITORY}",
		"https://example.test/skills.git?access_token=${AL_SKILLS_TOKEN}",
		"https://example.test/skills.git?depth=1",
	} {
		if err := ValidateRepository(repository); err != nil {
			t.Fatalf("ValidateRepository(%q) = %v, want accepted", repository, err)
		}
	}

	// #nosec G101 -- invented credentials in a fixture proving literal secrets are refused without echoing them.
	for _, tc := range []struct {
		name, repository, want, secret string
	}{
		{"password", "https://user:pa55phrase@example.test/skills.git", "literal password", "pa55phrase"},
		{"http password", "http://user:pa55phrase@example.test/skills.git", "literal password", "pa55phrase"},
		{"ssh password", "ssh://git:pa55phrase@example.test/skills.git", "literal password", "pa55phrase"},
		{"bare https token", "https://ghp_literalvalue@example.test/s.git", "literal credentials", "ghp_literalvalue"},
		{"uppercase scheme", "HTTPS://ghp_literalvalue@example.test/s.git", "literal credentials", "ghp_literalvalue"},
		{"partly literal password", "https://user:${AL_TOKEN}pa55phrase@example.test/s.git", "literal password", "pa55phrase"},
		{"partly literal userinfo", "https://${AL_TOKEN}ghp_literalvalue@example.test/s.git", "literal credentials", "ghp_literalvalue"},
		{"password containing at", "https://user:pa55@phrase@example.test/s.git", "literal password", "pa55@phrase"},
		{"foreign namespace", "https://${SKILLS_TOKEN}@example.test/s.git", "outside the AL_ namespace", ""},
		{"query access token", "https://example.test/s.git?access_token=ghp_literalvalue", `"access_token" query parameter`, "ghp_literalvalue"},
		{"query api key", "https://example.test/s.git?depth=1&api_key=ghp_literalvalue", `"api_key" query parameter`, "ghp_literalvalue"},
		{"query behind placeholder", "${AL_SKILLS_REPOSITORY}?token=ghp_literalvalue", `"token" query parameter`, "ghp_literalvalue"},
		{"encoded query key", "https://example.test/s.git?access%5Ftoken=ghp_literalvalue", `"access_token" query parameter`, "ghp_literalvalue"},
		{"placeholder scheme", "${AL_SCHEME}://ghp_literalvalue@example.test/s.git", "literal credentials", "ghp_literalvalue"},
		{"unknown scheme", "ftps://ghp_literalvalue@example.test/s.git", "literal credentials", "ghp_literalvalue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateRepository(tc.repository)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateRepository(%q) = %v, want %q", tc.repository, err, tc.want)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("ValidateRepository(%q) echoed credential: %v", tc.repository, err)
			}
		})
	}
}

func TestValidateRepositoryRestrictsLiteralTransports(t *testing.T) {
	t.Parallel()
	for _, repository := range []string{
		"https://example.test/skills.git",
		"ssh://git@example.test/org/skills.git",
		"git://example.test/skills.git",
		"file:///tmp/skills.git",
		"git@example.test:org/skills.git",
		"../skills.git",
	} {
		if err := ValidateRepository(repository); err != nil {
			t.Fatalf("ValidateRepository(%q) = %v", repository, err)
		}
	}
	for _, repository := range []string{
		"http://example.test/skills.git",
		"ftp://example.test/skills.git",
		"ext::sh -c true",
		"ssh::git@example.test/org/skills.git",
		"https::example.test/skills.git",
		"unknown://example.test/skills.git",
	} {
		if err := ValidateRepository(repository); err == nil || !strings.Contains(err.Error(), "not supported") {
			t.Fatalf("ValidateRepository(%q) = %v, want unsupported transport", repository, err)
		}
	}
}

func TestCommitIDValidation(t *testing.T) {
	t.Parallel()
	sha1 := "0123456789abcdef0123456789abcdef01234567"
	sha256 := strings.Repeat("ab", 32)
	for _, valid := range []string{sha1, sha256, strings.ToUpper(sha1), " \t" + sha1 + "\r\n"} {
		if !IsCommitID(valid) {
			t.Fatalf("IsCommitID(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"0123456", "main", "v1.0.0", strings.Repeat("g", 40), strings.Repeat("a", 41), strings.Repeat("a", 63), "\u00a0" + sha1, sha256 + "\u00a0"} {
		if IsCommitID(invalid) {
			t.Fatalf("IsCommitID(%q) = true, want false", invalid)
		}
	}
	if err := ValidateCommitID(sha1); err != nil {
		t.Fatalf("ValidateCommitID(sha1) = %v", err)
	}
	if err := ValidateCommitID(sha256); err != nil {
		t.Fatalf("ValidateCommitID(sha256) = %v", err)
	}
	if err := ValidateCommitID(strings.ToUpper(sha1)); err == nil || !strings.Contains(err.Error(), "lowercase hexadecimal") {
		t.Fatalf("ValidateCommitID(uppercase) = %v", err)
	}
	if err := ValidateCommitID("0123456"); err == nil || !strings.Contains(err.Error(), "40 or 64") {
		t.Fatalf("ValidateCommitID(short) = %v", err)
	}
}
