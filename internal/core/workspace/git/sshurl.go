package git

import (
	"errors"
	"strconv"
	"strings"
)

// SSHURL is a parsed ssh://user@host[:port]/path. Port is 0 when absent.
type SSHURL struct {
	User string
	Host string
	Port int
	Path string
}

// ParseSSHURL accepts only ssh://user@host[:port]/path without any escape or
// expansion: git decodes the whole URL and the server expands "~", so
// anything else would be checked in one form and used in another. An error
// names the wrong part and never shows the URL, which may hold a password.
func ParseSSHURL(raw string) (SSHURL, error) {
	rest, ok := strings.CutPrefix(raw, "ssh://")
	if !ok {
		return SSHURL{}, errors.New("ssh url: the scheme is not ssh://")
	}
	authority, path, hasPath := strings.Cut(rest, "/")
	user, hostPort, ok := strings.Cut(authority, "@")
	if !ok || !validSSHUser(user) {
		return SSHURL{}, errors.New("ssh url: the user is missing or not allowed (letters, digits, dot, underscore, hyphen; no password)")
	}
	host, portText, hasPort := strings.Cut(hostPort, ":")
	if !validSSHHost(host) {
		return SSHURL{}, errors.New("ssh url: the host is not a DNS name or an IPv4 address")
	}
	port := 0
	if hasPort {
		var err error
		if port, err = strconv.Atoi(portText); err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != portText {
			return SSHURL{}, errors.New("ssh url: the port is not a number from 1 to 65535")
		}
	}
	if !hasPath || !validSSHPath(path) {
		return SSHURL{}, errors.New("ssh url: the path is missing or not allowed (segments of letters, digits, dot, underscore, hyphen, plus; none is empty, . or .. or starts with a hyphen)")
	}
	return SSHURL{User: user, Host: host, Port: port, Path: "/" + path}, nil
}

func validSSHUser(s string) bool {
	return s != "" && (isAlnum(s[0]) || s[0] == '_') && onlyAlnumOr(s, "._-")
}

func validSSHHost(s string) bool {
	return s != "" && isAlnum(s[0]) && isAlnum(s[len(s)-1]) && onlyAlnumOr(s, ".-")
}

// validSSHPath checks a path without its leading slash.
func validSSHPath(s string) bool {
	for seg := range strings.SplitSeq(s, "/") {
		if seg == "" || seg == "." || seg == ".." || seg[0] == '-' || !onlyAlnumOr(seg, "._-+") {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

func onlyAlnumOr(s, extra string) bool {
	for i := range len(s) {
		if !isAlnum(s[i]) && strings.IndexByte(extra, s[i]) < 0 {
			return false
		}
	}
	return true
}
