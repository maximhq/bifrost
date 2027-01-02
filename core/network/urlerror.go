package network

import (
	"net/url"
	"strings"
)

// withoutURL is an error whose text leaves out the request URLs its chain quotes.
type withoutURL struct {
	error
	text string
}

// Error returns the text without the URLs.
func (e withoutURL) Error() string { return e.text }

// Unwrap returns the error as it was, so errors.Is and errors.As still reach its causes.
func (e withoutURL) Unwrap() error { return e.error }

// WithoutURL returns err with the request URLs that net/http and net/url quote in it (*url.Error) left
// out of its text, since a path or query can hold a credential. So is what a cause quotes of a URL in plain
// text (urlErrorCause). What failed stays, down to the host of a failed dial. An error that quotes none is
// returned as it is, and nil for nil.
func WithoutURL(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	clean := stripURLs(text, err)
	if clean == text {
		return err
	}
	return withoutURL{error: err, text: clean}
}

// stripURLs replaces in text the text of every *url.Error in err's tree with that of its cause.
func stripURLs(text string, err error) string {
	if quoted, ok := err.(*url.Error); ok && quoted.Err != nil {
		text = strings.ReplaceAll(text, quoted.Error(), urlErrorCause(quoted.Err.Error()))
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		if cause := wrapped.Unwrap(); cause != nil {
			text = stripURLs(text, cause)
		}
	case interface{ Unwrap() []error }:
		for _, cause := range wrapped.Unwrap() {
			if cause != nil {
				text = stripURLs(text, cause)
			}
		}
	}
	return text
}

// urlErrorCause returns the text of a *url.Error's cause without what net/http and net/url quote of a URL
// in it as plain text: the Location header of a redirect that does not parse, with the parse error that
// quotes it again, and what follows the host's first colon when it is not a port, which is the start of
// the password in a URL whose password holds an unescaped slash.
func urlErrorCause(cause string) string {
	const badLocation, badPort, afterHost = "failed to parse Location header", "invalid port", " after host"
	switch {
	case strings.HasPrefix(cause, badLocation+` "`):
		return badLocation
	case strings.HasPrefix(cause, badPort+` "`) && strings.HasSuffix(cause, afterHost):
		return badPort + afterHost
	}
	return cause
}
