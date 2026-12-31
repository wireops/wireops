package tools

import (
	"errors"
	"io"
	"strings"

	"github.com/compose-spec/compose-go/v2/template"
	"gopkg.in/yaml.v3"
)

// unresolvedInterpolations reports missing names in Compose values in source
// order. The notice uses key presence alone, so it can only follow branches
// whose conditions do not depend on whether a defined value is empty.
func unresolvedInterpolations(content string, defined map[string]bool) []string {
	var missing []string
	seen := map[string]bool{}
	report := func(name string) {
		if !defined[name] && !seen[name] {
			seen[name] = true
			missing = append(missing, name)
		}
	}
	// Use Compose's tokenizer for escapes, bare names and nested expressions.
	// The callbacks inspect names and applicable branches without interpolating
	// real values or letting Compose log speculative warnings.
	mapping := func(name string) (string, bool) {
		report(name)
		return "", defined[name]
	}
	var scan func(string)
	var remaining int
	modifier := func(expr string, _ template.Mapping) (string, bool, error) {
		operator := strings.IndexAny(expr, ":-+?")
		if operator < 0 {
			return "", false, nil // Compose calls mapping for a plain reference.
		}
		name, suffix := expr[:operator], expr[operator:]
		op := strings.TrimPrefix(suffix, ":")
		switch op[0] {
		case '?':
			report(name)
		case '-':
			if !defined[name] {
				scan(op[1:])
			}
		case '+':
			if defined[name] && suffix == op {
				scan(op[1:])
			}
		}
		return "", true, nil
	}
	// The tokenizer can revisit nested fallbacks and the rest of a match.
	// Charge both paths to the same per-value budget.
	replace := func(match string, mapping template.Mapping, cfg *template.Config) (string, error) {
		if len(match) > remaining {
			return "", nil
		}
		remaining -= len(match)
		return template.DefaultReplacementFunc(match, mapping, cfg)
	}
	scan = func(value string) {
		if len(value) > remaining {
			return
		}
		remaining -= len(value)
		_, _ = template.SubstituteWithOptions(value, mapping, template.WithoutLogging,
			template.WithSubstitutionFunction(modifier), template.WithReplacementFunction(replace))
	}

	dec := yaml.NewDecoder(strings.NewReader(content))
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return missing
		} else if err != nil {
			return nil
		}
		scanComposeValues(&doc, map[*yaml.Node]bool{}, func(value string) {
			remaining = max(64<<10, 32*len(value))
			scan(value)
		})
	}
}

func scanComposeValues(node *yaml.Node, visited map[*yaml.Node]bool, scan func(string)) {
	if node == nil || visited[node] || node.Tag == "!reset" {
		return
	}
	visited[node] = true
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			scanComposeValues(child, visited, scan)
		}
	case yaml.MappingNode:
		for i := 1; i < len(node.Content); i += 2 {
			scanComposeValues(node.Content[i], visited, scan)
		}
	case yaml.AliasNode:
		scanComposeValues(node.Alias, visited, scan)
	case yaml.ScalarNode:
		if node.Tag == "!!str" || node.Tag == "!override" {
			scan(node.Value)
		}
	}
}
