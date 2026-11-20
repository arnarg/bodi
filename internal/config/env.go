package config

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Environment substitution (docs/implementation.md, "Configuration").
//
// Scalar values may reference environment variables:
//
//	${NAME}            the variable's value; an error if it is unset
//	${NAME:-default}   the value, or default if unset or empty
//	$${                a literal "${"
//
// Only the ${…} form is recognised, so a bare "$" (e.g. in a prompt) is
// left alone. Substitution happens on the parsed YAML tree, value by
// value: a variable can't inject YAML structure, and map keys are never
// expanded. Unquoted values are re-typed after substitution, so
// `requests_per_hour: ${RATE}` still decodes into an int; quote a value
// ("${X}") to force a string. `modules:` sections are covered too, since
// they are decoded from the same tree.

var envRef = regexp.MustCompile(`\$\$\{|\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// expandEnv substitutes environment references in every scalar value of
// the tree, reporting every missing variable in one error.
func expandEnv(root *yaml.Node, lookup func(string) (string, bool)) error {
	var missing []string
	var walk func(n *yaml.Node, isKey bool)
	walk = func(n *yaml.Node, isKey bool) {
		switch n.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c, false)
			}
		case yaml.MappingNode:
			for i, c := range n.Content {
				walk(c, i%2 == 0)
			}
		case yaml.ScalarNode:
			if isKey || !strings.Contains(n.Value, "${") {
				return
			}
			n.Value = envRef.ReplaceAllStringFunc(n.Value, func(m string) string {
				if m == "$${" {
					return "${"
				}
				sub := envRef.FindStringSubmatch(m)
				name, hasDef, def := sub[1], sub[2] != "", sub[3]
				if v, ok := lookup(name); ok && (v != "" || !hasDef) {
					return v
				}
				if hasDef {
					return def
				}
				missing = append(missing, fmt.Sprintf("%s (line %d)", name, n.Line))
				return ""
			})
			if n.Style == 0 { // plain scalar: let the decoder re-resolve its type
				n.Tag = ""
			}
		}
	}
	walk(root, false)
	if len(missing) > 0 {
		return errors.New("config references unset environment variables: " + strings.Join(missing, ", "))
	}
	return nil
}

// parseWithEnv parses YAML, substitutes environment references and
// decodes into out.
func parseWithEnv(data []byte, out any) error {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}
	if root.Kind == 0 {
		return nil // empty file
	}
	if err := expandEnv(&root, os.LookupEnv); err != nil {
		return err
	}
	return root.Decode(out)
}
