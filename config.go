package main

import (
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/mevdschee/websip-server/internal/core"
)

// secrets are the settings that only the file may have. Everybody on the machine
// can see the command line.
var secrets = map[string]bool{"resend-key": true}

// parseSettings reads the settings from the command line, and from the file
// that -config names. Both have the same names, and the command line wins.
func parseSettings(set *flag.FlagSet, args []string) error {
	path := set.String("config", "", "file with these settings, one \"name = value\" on a line; what is on the command line goes first")
	if err := set.Parse(args); err != nil {
		return err
	}
	if set.NArg() > 0 {
		return fmt.Errorf("%q is not a setting", set.Arg(0))
	}
	given := map[string]bool{}
	set.Visit(func(f *flag.Flag) { given[f.Name] = true })
	for name := range secrets {
		if given[name] {
			return fmt.Errorf("%s is a secret, so it can only be in the file that -config names", name)
		}
	}
	if *path == "" {
		return nil
	}
	text, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	info, err := os.Stat(*path)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, line := range strings.Split(string(text), "\n") {
		line = strings.TrimSpace(line)
		// Only a whole line is a comment, because a value may have a # in it.
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		switch {
		case !ok:
			return fmt.Errorf("%s, line %d: want name = value", *path, i+1)
		case name == "config" || set.Lookup(name) == nil:
			return fmt.Errorf("%s, line %d: there is no setting %q", *path, i+1, name)
		case seen[name]:
			return fmt.Errorf("%s, line %d: %s is in here twice", *path, i+1, name)
		}
		seen[name] = true
		if secrets[name] && value != "" && info.Mode().Perm()&0o004 != 0 {
			return fmt.Errorf("%s has %s in it and everybody can read it; chmod 600 it", *path, name)
		}
		if given[name] {
			continue
		}
		if err := set.Set(name, value); err != nil {
			return fmt.Errorf("%s, line %d: %q is not a value for %s: %w", *path, i+1, value, name, err)
		}
	}
	return nil
}

// parseServers reads the servers to federate with: a host, with or without a
// port, for each id. This server may be among them, so that all of them can have
// the same list.
func parseServers(list string) (map[string]string, error) {
	servers, hosts := map[string]string{}, map[string]bool{}
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, host, ok := strings.Cut(entry, "=")
		id, host = strings.TrimSpace(id), strings.ToLower(strings.TrimSpace(host))
		switch {
		case !ok:
			return nil, fmt.Errorf("%q is not id=host", entry)
		case !core.ValidServer(id):
			return nil, fmt.Errorf("%q is not three digits that do not begin with a zero", id)
		case !validHost(host):
			return nil, fmt.Errorf("%q is not a host, with or without a port", host)
		case servers[id] != "":
			return nil, fmt.Errorf("%s is in there twice", id)
		case hosts[host]:
			return nil, fmt.Errorf("%s is in there twice", host)
		}
		servers[id], hosts[host] = host, true
	}
	return servers, nil
}

func validHost(s string) bool {
	u, err := url.Parse("https://" + s)
	if err != nil || u.Host != s || u.Hostname() == "" || strings.ContainsAny(s, " _") || strings.HasSuffix(s, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		_, err := net.LookupPort("tcp", port)
		return err == nil
	}
	return true
}
