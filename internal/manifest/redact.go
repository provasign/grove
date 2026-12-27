package manifest

import (
	"regexp"
	"strings"
)

// A build file can name a dependency by URL, and people put a user name
// and a token in it (git+https://bob:TOKEN@git.example.com/...). What is
// read here ends up in bills of materials and uploads, which go to more
// people than the repository, so credentials are dropped on the way in.
var (
	reURLUser = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*)://([^/\s"'<>?#]*)@`)
	// The value of a query or fragment parameter that names a credential.
	reURLSecret = regexp.MustCompile(`(?i)([?&](?:[a-z0-9_.-]*(?:token|secret|password|passwd|signature|credential|api[_-]?key|access[_-]?key)[a-z0-9_.-]*|sig|key|auth|pwd)=)[^&#\s"'<>]+`)
)

// redactURLs removes user names, passwords and credential parameters from
// the URLs in s. The user of an ssh URL stays without its password: "git@"
// is part of the address and no secret.
func redactURLs(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	s = reURLUser.ReplaceAllStringFunc(s, func(m string) string {
		g := reURLUser.FindStringSubmatch(m)
		if user, _, _ := strings.Cut(g[2], ":"); strings.HasSuffix(strings.ToLower(g[1]), "ssh") && user != "" {
			return g[1] + "://" + user + "@"
		}
		return g[1] + "://"
	})
	return reURLSecret.ReplaceAllString(s, "${1}REDACTED")
}

func redactResolved(r *Resolved) {
	for _, f := range []*string{&r.Name, &r.Version, &r.Note, &r.Asks, &r.Current, &r.Path} {
		*f = redactURLs(*f)
	}
	for k, v := range r.Qualifiers {
		r.Qualifiers[k] = redactURLs(v)
	}
}

func redactNode(n *GraphNode) { n.Name, n.Version = redactURLs(n.Name), redactURLs(n.Version) }
