package serverbind

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ann(v string) map[string]string { return map[string]string{AnnotationServerHost: v} }

func TestServerIsHostAndPortOnly(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/org/repo.git":             "github.com",
		"https://GitHub.com/org/repo.git":             "github.com",
		"https://github.com:443/org/repo.git":         "github.com",
		"https://user:pass@github.com/org/repo.git":   "github.com",
		"https://git.example.com:8443/x.git":          "git.example.com:8443",
		"http://git.internal:3000/x.git":              "http://git.internal:3000",
		"http://git.internal/x.git":                   "http://git.internal",
		"http://git.internal:80/x.git":                "http://git.internal",
		"https://[::1]:8443/x.git":                    "[::1]:8443",
		"https://github.com/org/repo.git?x=1#frag":    "github.com",
		"https://dev.azure.com/org/project/_git/repo": "dev.azure.com",
	} {
		got, ok := Server(url)
		require.True(t, ok, url)
		require.Equal(t, want, got, url)
	}
	for _, url := range []string{"", "github.com/org/repo", "ssh://git@github.com/org/repo.git", "git@github.com:org/repo.git", "file:///tmp/x", "https:///path"} {
		_, ok := Server(url)
		require.False(t, ok, url)
	}
}

func TestCheck(t *testing.T) {
	const github = "https://github.com/org/repo.git"
	cases := map[string]struct {
		url         string
		annotations map[string]string
		wantNamed   bool
		wantRefused bool
	}{
		"no annotation: used":                   {github, nil, false, false},
		"listed":                                {github, ann("github.com"), true, false},
		"listed among others, with blanks":      {github, ann("gitlab.com , github.com ,git.example.com:8443"), true, false},
		"empty parts are skipped":               {github, ann(",,github.com,"), true, false},
		"listed with https:// in front":         {github, ann("https://github.com"), true, false},
		"listed with the default port":          {github, ann("github.com:443"), true, false},
		"another host":                          {github, ann("gitlab.com"), true, true},
		"a longer host name":                    {github, ann("github.com.example.org"), true, true},
		"a sibling host name":                   {"https://gist.github.com/x", ann("github.com"), true, true},
		"an asterisk is just a name":            {github, ann("*"), true, true},
		"a wildcard host":                       {github, ann("*.github.com"), true, true},
		"an entry that is not only a host":      {github, ann("github.com/org"), true, true},
		"upper case makes no difference":        {github, ann("GitHub.com"), true, false},
		"a trailing dot in the entry":           {github, ann("github.com."), true, false},
		"a trailing dot before the port":        {"https://git.example.com:8443/x.git", ann("git.example.com.:8443"), true, false},
		"a trailing dot in the url":             {"https://github.com./org/repo.git", ann("github.com"), true, false},
		"the port of another scheme's default":  {"https://github.com:80/x.git", ann("github.com"), true, true},
		"present but empty: nothing is allowed": {github, ann(""), true, true},
		"present with blanks only":              {github, ann(" , "), true, true},
		"the port must be listed":               {"https://git.example.com:8443/x.git", ann("git.example.com"), true, true},
		"the port listed":                       {"https://git.example.com:8443/x.git", ann("git.example.com:8443"), true, false},
		"plain http needs the scheme":           {"http://git.internal:3000/x.git", ann("git.internal:3000"), true, true},
		"plain http with the scheme":            {"http://git.internal:3000/x.git", ann("http://git.internal:3000"), true, false},
		"https is not allowed by a plain entry": {"https://git.internal:3000/x.git", ann("http://git.internal:3000"), true, true},
		"plain http default port":               {"http://git.internal/x.git", ann("http://git.internal:80"), true, false},
		"user information is refused":           {"https://token@github.com/org/repo.git", ann("github.com"), true, true},
		"user information and no annotation":    {"https://token@github.com/org/repo.git", nil, false, false},
		"a scheme without a server":             {"ssh://git@github.com/org/repo.git", ann("github.com"), true, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			named, err := Check("creds", tc.url, false, tc.annotations)
			require.Equal(t, tc.wantNamed, named)
			if tc.wantRefused {
				var refusal *Refusal
				require.ErrorAs(t, err, &refusal)
				require.NotContains(t, err.Error(), "token@", "no user information in a message")
				return
			}
			require.NoError(t, err)
		})
	}
}

// The one switch: with it on, a Secret that names no server is refused and told what to add.
func TestRequireNamedIsTheOneSwitch(t *testing.T) {
	defer func(old bool) { RequireNamed = old }(RequireNamed)

	RequireNamed = false
	named, err := Check("creds", "https://github.com/org/repo.git", false, nil)
	require.NoError(t, err)
	require.False(t, named)

	RequireNamed = true
	_, err = Check("creds", "https://github.com/org/repo.git", false, nil)
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, `Secret "creds" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "github.com" to it.`, err.Error())
	// A Secret that names its server is unaffected.
	named, err = Check("creds", "https://github.com/org/repo.git", false, ann("github.com"))
	require.NoError(t, err)
	require.True(t, named)
}

func TestHintSaysExactlyWhatToAdd(t *testing.T) {
	require.Equal(t, `Secret "x" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "github.com" to it.`,
		Hint("x", "https://user:secret@github.com/org/repo.git"))
	require.Equal(t, `Secret "x" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "http://git.internal:3000" to it.`,
		Hint("x", "http://git.internal:3000/a/b.git"))
	require.NotContains(t, Hint("x", "https://user:secret@github.com/org/repo.git"), "secret@")
}

func TestBindingCondition(t *testing.T) {
	const github = "https://github.com/org/repo.git"

	// Nothing used: nothing to say.
	var none Binding
	_, ok := none.Condition()
	require.False(t, ok)
	var nilBinding *Binding
	_, ok = nilBinding.Condition()
	require.False(t, ok)

	// A Secret that names no server: False, with the exact instruction.
	var unnamed Binding
	require.NoError(t, unnamed.Add("creds", github, false, nil))
	cond, ok := unnamed.Condition()
	require.True(t, ok)
	require.EqualValues(t, "CredentialServerNamed", cond.Type)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.EqualValues(t, "ServerNotNamed", cond.Reason)
	require.Equal(t, `Secret "creds" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "github.com" to it.`, cond.Message)

	// The same Secret for two servers: one sentence with both entries.
	var two Binding
	require.NoError(t, two.Add("creds", github, false, nil))
	require.NoError(t, two.Add("creds", "https://gitlab.com/x/y.git", false, nil))
	require.NoError(t, two.Add("creds", github, false, nil))
	cond, _ = two.Condition()
	require.Equal(t, `Secret "creds" doesn't say which server it may be sent to. Add the annotation git.krateo.io/server-host: "github.com,gitlab.com" to it.`, cond.Message)

	// Every Secret names its server: True.
	var named Binding
	require.NoError(t, named.Add("creds", github, false, ann("github.com")))
	cond, ok = named.Condition()
	require.True(t, ok)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.EqualValues(t, "ServerNamed", cond.Reason)

	// One Secret that names none is enough for False, and the one that names its server is not listed.
	var mixed Binding
	require.NoError(t, mixed.Add("named", github, false, ann("github.com")))
	require.NoError(t, mixed.Add("unnamed", github, false, nil))
	cond, _ = mixed.Condition()
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Contains(t, cond.Message, `"unnamed"`)
	require.NotContains(t, cond.Message, `"named"`)

	// A refusal is an error that Err keeps; the condition still says that the Secret names a server.
	var refused Binding
	require.Error(t, refused.Add("creds", github, false, ann("gitlab.com")))
	require.Error(t, refused.Err())
	cond, ok = refused.Condition()
	require.True(t, ok)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
}

// With the annotation, the certificate of the server has to be checked. Without it nothing changes.
func TestInsecureIsRefusedWithTheAnnotationOnly(t *testing.T) {
	const github = "https://github.com/org/repo.git"
	_, err := Check("creds", github, true, ann("github.com"))
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	require.Contains(t, err.Error(), "spec.insecure")

	_, err = Check("creds", github, false, ann("github.com"))
	require.NoError(t, err)
	_, err = Check("creds", github, true, nil)
	require.NoError(t, err)
}
