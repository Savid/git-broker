package github

import (
	"slices"
	"testing"
)

// A mistyped name in the lists would close a field without anyone noticing.
func TestListedFieldsExist(t *testing.T) {
	t.Parallel()

	for _, list := range []map[string][]string{sameRepo, links, credentials} {
		for name, fields := range list {
			def := schema.Types[name]
			if def == nil {
				t.Fatalf("GitHub has no type %s", name)
			}

			if i := slices.IndexFunc(fields, func(f string) bool { return def.Fields.ForName(f) == nil }); i >= 0 {
				t.Errorf("GitHub has no field %s.%s", name, fields[i])
			}
		}
	}

	for _, name := range slices.Concat(people, []string{"AgentAssignmentInput"}) {
		if schema.Types[name] == nil {
			t.Errorf("GitHub has no type %s", name)
		}
	}

	for _, names := range mutations {
		for _, name := range names {
			if schema.Mutation.Fields.ForName(name) == nil {
				t.Errorf("GitHub has no mutation %s", name)
			}
		}
	}
}
