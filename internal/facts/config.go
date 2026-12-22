// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package facts

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// Config tunes how facts are gathered. The zero value is not useful; start from
// DefaultConfig (or LoadConfig, which fills unset fields from the defaults).
type Config struct {
	// NonCodeLanguages are GitHub linguist languages that do not, on their own,
	// make a repository "code". A repository whose detected languages all fall in
	// this set is is_code=false. When omitted from a config file the built-in
	// default list is used; an explicit empty list means "every language is code".
	NonCodeLanguages []string `json:"nonCodeLanguages,omitzero"`

	// Probes are operator-defined file probes, referenced from a selector as
	// custom:<name>.
	Probes []Probe `json:"probes,omitzero"`
}

// Probe is a generic "file exists" / "JSON path equals value" check.
//
//   - Path only: true when Path exists as a file in the repository's default branch.
//   - Path + JSONPath + Equals: true when Path is a JSON file and the value at
//     JSONPath equals Equals. A file that is not valid JSON, a missing path, or a
//     different value is false.
type Probe struct {
	// Name is the probe's identifier; reference it as custom:<name>.
	Name string `json:"name"`
	// Path is the repository-relative file path, e.g. ".github/CODEOWNERS".
	Path string `json:"path"`
	// JSONPath is a dot-separated path into the file's JSON document, e.g.
	// "features.review.enabled". Numeric segments index arrays. Requires Equals.
	JSONPath string `json:"jsonPath,omitempty"`
	// Equals is the JSON value expected at JSONPath (any JSON type, including
	// null). Not a pointer: decoding JSON null into a pointer yields nil, which
	// would be indistinguishable from an omitted value.
	Equals json.RawMessage `json:"equals,omitzero"`
}

// probeNameRE matches the <name> part of custom:<name>. It must stay in sync
// with the CEL rule on api/v1.RepoPredicate.
var probeNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// defaultNonCodeLanguages is the built-in non-code list.
//
// Shell and Jupyter Notebook are intentionally here: deployment/config repos are
// mostly YAML (which linguist does not report at all), so their only detected
// languages are often leftover shell glue or notebooks. Counting those as code
// misclassifies pure deployment repos. Genuine shell tools are the exception and
// can be carved in via the selector rather than treating all shell as code.
var defaultNonCodeLanguages = []string{
	"Markdown", "Text", "HTML", "CSS",
	"YAML", "JSON", "TOML", "XML", "CSV",
	"Dockerfile", "HCL", "Makefile", "Jsonnet",
	"Mustache", "Smarty", "Gherkin", "reStructuredText",
	"Shell", "Jupyter Notebook",
}

// DefaultConfig returns the built-in configuration: the default non-code
// language list and no custom probes.
func DefaultConfig() Config {
	return Config{NonCodeLanguages: slices.Clone(defaultNonCodeLanguages)}
}

// LoadConfig reads a YAML or JSON config file. Fields that are absent fall back
// to DefaultConfig. The result is validated.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read facts config: %w", err)
	}
	return ParseConfig(raw)
}

// ParseConfig parses a YAML or JSON config document. Fields that are absent
// fall back to DefaultConfig. The result is validated.
func ParseConfig(raw []byte) (Config, error) {
	// Decode into pointers so "absent" and "explicitly empty" are distinguishable.
	var doc struct {
		NonCodeLanguages *[]string `json:"nonCodeLanguages"`
		Probes           []Probe   `json:"probes"`
	}
	if err := yaml.UnmarshalStrict(raw, &doc); err != nil {
		return Config{}, fmt.Errorf("parse facts config: %w", err)
	}
	cfg := DefaultConfig()
	if doc.NonCodeLanguages != nil {
		cfg.NonCodeLanguages = *doc.NonCodeLanguages
	}
	cfg.Probes = doc.Probes
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks probe definitions: names must be unique DNS labels, paths
// non-empty, and JSONPath/Equals set together.
func (c Config) Validate() error {
	var errs []error
	seen := make(map[string]bool, len(c.Probes))
	for i, p := range c.Probes {
		switch {
		case !probeNameRE.MatchString(p.Name):
			errs = append(errs, fmt.Errorf("probes[%d]: name %q must be a lowercase DNS label", i, p.Name))
		case seen[p.Name]:
			errs = append(errs, fmt.Errorf("probes[%d]: duplicate name %q", i, p.Name))
		}
		seen[p.Name] = true
		if strings.TrimSpace(p.Path) == "" {
			errs = append(errs, fmt.Errorf("probes[%d] (%s): path is required", i, p.Name))
		}
		if (p.JSONPath == "") != (p.Equals == nil) {
			errs = append(errs, fmt.Errorf("probes[%d] (%s): jsonPath and equals must be set together", i, p.Name))
		}
		if p.Equals != nil && !json.Valid(p.Equals) {
			errs = append(errs, fmt.Errorf("probes[%d] (%s): equals is not valid JSON", i, p.Name))
		}
		if p.JSONPath != "" && slices.Contains(strings.Split(p.JSONPath, "."), "") {
			errs = append(errs, fmt.Errorf("probes[%d] (%s): jsonPath %q has an empty segment", i, p.Name, p.JSONPath))
		}
	}
	return errors.Join(errs...)
}

// Probe returns the probe with the given name.
func (c Config) Probe(name string) (Probe, bool) {
	i := slices.IndexFunc(c.Probes, func(p Probe) bool { return p.Name == name })
	if i < 0 {
		return Probe{}, false
	}
	return c.Probes[i], true
}
