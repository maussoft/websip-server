package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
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
