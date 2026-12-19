package plugin

import "testing"

func TestValidateGitURL(t *testing.T) {
	t.Setenv("DOIMUS_ALLOW_LOCAL_GIT", "")

	valid := []string{
		"https://github.com/doimushome/doimus-hue",
		"https://github.com/doimushome/doimus-tuya.git",
		"https://example.com/a/b#tag",
	}
	for _, u := range valid {
		if err := validateGitURL(u); err != nil {
			t.Errorf("validateGitURL(%q) = %v; want nil", u, err)
		}
	}

	invalid := []string{
		"",
		"http://github.com/doimushome/doimus-hue",  // plaintext http
		"git@github.com:doimushome/doimus-hue.git", // SSH/internal host
		"file:///tmp/local-repo",                   // local path
		"https://github.com/foo bar",               // space
		"https://github.com/foo;rm -rf /",          // shell metacharacters
	}
	for _, u := range invalid {
		if err := validateGitURL(u); err == nil {
			t.Errorf("validateGitURL(%q) = nil; want error", u)
		}
	}

	// file:// is accepted only with the explicit dev flag.
	t.Setenv("DOIMUS_ALLOW_LOCAL_GIT", "1")
	if err := validateGitURL("file:///tmp/local-repo"); err != nil {
		t.Errorf("file:// with DOIMUS_ALLOW_LOCAL_GIT=1 = %v; want nil", err)
	}
	// The dev flag must not re-open other schemes.
	if err := validateGitURL("git@github.com:doimushome/doimus-hue.git"); err == nil {
		t.Error("git@ must stay rejected even with DOIMUS_ALLOW_LOCAL_GIT=1")
	}
}
