package git

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSameServer(t *testing.T) {
	cases := []struct {
		from, to string
		same     bool
	}{
		{"https://git.test/a", "https://git.test/b", true},
		{"https://git.test/a", "https://GIT.test./a", true},
		{"https://git.test/a", "https://git.test:443/a", true},
		{"http://git.test/a", "http://git.test:80/a", true},
		{"http://git.test/a", "https://git.test/a", true},
		{"http://git.test:80/a", "https://git.test:443/a", true},
		{"https://git.test/a", "http://git.test/a", false},
		{"https://git.test/a", "http://git.test:443/a", false},
		{"https://git.test/a", "https://git.test:8443/a", false},
		{"http://git.test:8080/a", "https://git.test/a", false},
		{"http://git.test/a", "https://git.test:8443/a", false},
		{"https://git.test/a", "https://sub.git.test/a", false},
		{"https://git.test/a", "https://git.test.example/a", false},
		{"https://git.test/a", "https://other.test/a", false},
		{"https://git.test/a", "ssh://git.test/a", false},
	}
	for _, c := range cases {
		from, err := url.Parse(c.from)
		require.NoError(t, err)
		to, err := url.Parse(c.to)
		require.NoError(t, err)
		require.Equal(t, c.same, sameServer(from, to), "%s -> %s", c.from, c.to)
	}
}
