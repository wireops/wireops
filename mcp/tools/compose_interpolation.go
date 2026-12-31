package tools

import (
	"strings"

	"github.com/compose-spec/compose-go/v2/template"
	"gopkg.in/yaml.v3"
)

// unresolvedInterpolations reports missing names in Compose values in source
// order. The notice uses key presence alone, so it can only follow branches
// whose conditions do not depend on whether a defined value is empty.
func unresolvedInterpolations(content string, defined map[string]bool) []string {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return nil
	}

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
	scan = func(value string) {
		_, _ = template.SubstituteWithOptions(value, mapping, template.WithoutLogging, template.WithSubstitutionFunction(modifier))
	}
	scanComposeValues(&doc, scan)
	return missing
}

func scanComposeValues(node *yaml.Node, scan func(string)) {
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			scanComposeValues(child, scan)
		}
	case yaml.MappingNode:
		for i := 1; i < len(node.Content); i += 2 {
			scanComposeValues(node.Content[i], scan)
		}
	case yaml.ScalarNode:
		if node.Tag == "!!str" {
			scan(node.Value)
		}
	}
}
