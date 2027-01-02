package network

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWithoutURLKeepsTheCauseAndDropsTheURL checks that a request URL quoted anywhere in an error's chain
// leaves its text, that the causes stay reachable, and that other errors are returned as they are.
func TestWithoutURLKeepsTheCauseAndDropsTheURL(t *testing.T) {
	refused := errors.New("connection refused")
	quoted := func(marker string) error {
		return &url.Error{Op: "Get", URL: "http://host.example/s/" + marker + "/mcp?key=" + marker, Err: refused}
	}
	for name, tc := range map[string]struct {
		err  error
		text string
	}{
		"alone":   {quoted("secret"), "connection refused"},
		"wrapped": {fmt.Errorf("failed to connect: %w", quoted("secret")), "failed to connect: connection refused"},
		"joined":  {errors.Join(quoted("secret"), fmt.Errorf("again: %w", quoted("secret-2"))), "connection refused\nagain: connection refused"},
		"nested":  {fmt.Errorf("a: %w", &url.Error{Op: "Get", URL: "http://secret", Err: fmt.Errorf("b: %w", quoted("secret"))}), "a: b: connection refused"},
	} {
		got := WithoutURL(tc.err)
		require.Equal(t, tc.text, got.Error(), name)
		require.ErrorIs(t, got, refused, name)
		require.Equal(t, "outer: "+tc.text, fmt.Errorf("outer: %w", got).Error(), name)
	}
	require.NoError(t, WithoutURL(nil))
	require.Equal(t, refused, WithoutURL(refused))
}

// TestWithoutURLDropsWhatACauseQuotesOfAURL checks that a URL net/http or net/url quotes in a cause's plain
// text leaves the error's text too: a redirect's Location header that does not parse, and the part of a
// password that is read as the port.
func TestWithoutURLDropsWhatACauseQuotesOfAURL(t *testing.T) {
	for name, location := range map[string]string{
		"a path that does not parse": "http://host.example/s/secret%zz/mcp?key=secret",
		"quotes in the header":       `http://host.example/"secret": %zz"secret"`,
		"a relative reference":       "/s/secret%zz?key=secret",
		"a password with a slash":    "http://user:secret/more@host.example/",
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusTemporaryRedirect)
			}))
			defer server.Close()

			_, err := server.Client().Get(server.URL + "/s/secret/mcp")
			require.Error(t, err)
			require.Contains(t, err.Error(), "secret")
			got := WithoutURL(fmt.Errorf("failed to connect: %w", err))
			require.EqualError(t, got, "failed to connect: failed to parse Location header")
		})
	}

	_, err := url.Parse("http://user:secret/more@host.example/")
	require.ErrorContains(t, err, `invalid port ":secret" after host`)
	require.EqualError(t, WithoutURL(err), "invalid port after host")
}
