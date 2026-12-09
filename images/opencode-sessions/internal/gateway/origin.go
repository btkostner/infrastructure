package gateway

import (
	"errors"
	"net/url"
)

func originHost(origin string) (string, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("public OpenCode origin must be a bare HTTPS origin")
	}
	return parsed.Host, nil
}
