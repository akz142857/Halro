package config

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// A Retirement is a configuration key that no longer exists, recorded here so
// that meeting one names its replacement.
//
// Without the table an operator holding a released config meets the YAML
// decoder instead: `field elevation_window not found in type
// config.ModelCapabilityDetection` names a Go type and not the key that took
// over. That is what every released config got until this table existed. Every
// removal adds a row rather than a hand-written branch, so the next one cannot
// repeat it — and a key retired before the oldest snapshot still needs its row,
// because an operator who skipped several releases meets all of them at once.
//
// The table is not a compatibility layer. Nothing in the runtime reads a
// retired key: Decode refuses the file, and `halro config migrate` edits the
// file on disk so the retired key stops existing. The moment something read one
// of these values this would be exactly the compatibility layer pre-1.0.0
// exists to avoid.
type Retirement struct {
	// Path is the dotted YAML path the key had, as an operator's file still
	// spells it.
	Path string
	// ReplacedBy is the path that took the value over. Empty when the key was
	// removed and nothing replaced it.
	ReplacedBy string
	// Judgement, when set, is why a human has to decide rather than a migrator.
	// It is what refuses the mechanical move: a key whose name survived but
	// whose meaning did not, a security default that became stricter, or one
	// value splitting into two. An empty Judgement means moving the value is a
	// rename and nothing else.
	Judgement string
	// Why is the sentence an operator reads. It says what changed, not what to
	// type.
	Why string
}

// retirements is ordered outermost path first, so deleting a section is what
// removes the keys inside it.
var retirements = []Retirement{
	{
		Path:       "admin.model_capability_detection.elevation_window",
		ReplacedBy: "admin.reauth_elevation_window",
		Judgement: "the replacement is wider than what you set: the old window covered " +
			"capability detection alone, the new one covers every step-up endpoint. " +
			"Carrying the value across would apply a window chosen for one action to " +
			"all of them, so choose it again rather than inheriting it",
		Why: "re-authentication stopped being a model-capability-detection setting and " +
			"became one policy for every step-up endpoint",
	},
	{
		Path: "providers",
		Why: "provider connection defaults moved into the Admin-managed credential workflow, " +
			"where a connection is an object with a revision and an audit trail rather than a " +
			"line in a file the gateway reads at boot",
	},
	{
		Path: "providers.bedrock.region",
		Why: "the region belongs to the Bedrock credential the console holds, and is chosen " +
			"per connection rather than once per instance",
	},
	{
		Path: "gateway.stream_idle_timeout",
		Why: "it was declared, defaulted, validated as positive and documented, and read by " +
			"nothing — an operator who set it changed no behaviour and had no way to find that out",
	},
	{
		Path:       "tls.cert_file",
		ReplacedBy: "tls.certificates",
		Judgement: "one keypair became a list, and what the list should hold depends on what " +
			"you had: with TLS disabled or the paths empty it is `certificates: []`, because an " +
			"entry is refused both when TLS is off and when either path is blank; with real " +
			"paths it is one entry —\n        certificates:\n          - cert_file: <your cert_file>\n" +
			"            key_file: <your key_file>",
		Why: "TLS material is replaceable on SIGHUP and several keypairs can be served, so the " +
			"one pair of paths became a list of entries selected by SNI",
	},
	{
		Path:       "tls.key_file",
		ReplacedBy: "tls.certificates",
		Judgement:  "it is the second half of the keypair above and moves with it, not on its own",
		Why:        "the same list entry as tls.cert_file",
	},
	{
		Path:       "circuit_breaker",
		ReplacedBy: "routing",
		Why: "the breaker counted only upstreams that stopped answering, and counted an " +
			"upstream that answered and refused — a 429, a 401, a spent quota — as a " +
			"success that cleared the failure streak; routing covers both",
	},
	{
		Path:       "circuit_breaker.consecutive_failures",
		ReplacedBy: "routing.availability_failures",
		Why:        "the same count, under the policy that now owns upstreams which stop answering",
	},
	{
		Path:       "circuit_breaker.open_duration",
		ReplacedBy: "routing.suspend_for",
		Why: "the same first suspension, which now doubles towards routing.max_suspend_for " +
			"instead of staying fixed",
	},
	{
		Path:       "circuit_breaker.half_open_max_requests",
		ReplacedBy: "routing.probe_requests",
		Why:        "the same probe count, renamed to say what the requests are for",
	},
}

// Retirements returns the table. It is a copy: a caller reporting on it must not
// be able to edit what Decode refuses by.
func Retirements() []Retirement {
	out := make([]Retirement, len(retirements))
	copy(out, retirements)
	return out
}

// RetiredKeyError is what an operator holding a retired key gets instead of a
// decoder error naming a Go type.
type RetiredKeyError struct {
	Found []Retirement
	// Migratable reports whether `halro config migrate` can do the whole edit.
	Migratable bool
}

// Error is one line, because an error travels through log handlers and generic
// printers that would flatten anything else. A caller that can lay the findings
// out — the CLI's failure reporter — reads Found instead.
func (e *RetiredKeyError) Error() string {
	named := make([]string, 0, len(e.Found))
	for _, found := range e.Found {
		if found.ReplacedBy == "" {
			named = append(named, found.Path+" was removed")
			continue
		}
		named = append(named, found.Path+" is now "+found.ReplacedBy)
	}
	if len(named) == 1 {
		return "configuration holds a retired key: " + named[0]
	}
	return fmt.Sprintf("configuration holds %d retired keys: %s", len(named), strings.Join(named, "; "))
}

// Remedy is the sentence an operator acts on, kept beside the finding rather
// than repeated per key.
func (e *RetiredKeyError) Remedy() string {
	if e.Migratable {
		return "Run `halro config migrate --config <path>` to see the edit, then again " +
			"with --write to apply it. It carries your values across; a key you leave " +
			"unset takes its built-in default."
	}
	return "`halro config migrate` will not do this one for you — the reason is above. " +
		"It can still move every other retired key."
}

// findRetired returns the retired keys present in document order of the table.
func findRetired(root *yaml.Node) []Retirement {
	var found []Retirement
	for _, retirement := range retirements {
		if key, _ := lookupPath(root, retirement.Path); key != nil {
			found = append(found, retirement)
		}
	}
	return found
}

// lookupPath resolves a dotted path to its key and value nodes, or nil when the
// path is absent.
func lookupPath(root *yaml.Node, path string) (key, value *yaml.Node) {
	node := root
	if node != nil && node.Kind == yaml.DocumentNode {
		if len(node.Content) == 0 {
			return nil, nil
		}
		node = node.Content[0]
	}
	for _, segment := range strings.Split(path, ".") {
		if node == nil || node.Kind != yaml.MappingNode {
			return nil, nil
		}
		var next *yaml.Node
		for index := 0; index+1 < len(node.Content); index += 2 {
			if node.Content[index].Value == segment {
				key, next = node.Content[index], node.Content[index+1]
				break
			}
		}
		if next == nil {
			return nil, nil
		}
		node = next
	}
	return key, node
}

// MigrationAction is one edit `halro config migrate` made or would make.
type MigrationAction struct {
	Description string
	Removed     []string
	Added       []string
}

// MigrationResult is what Migrate did to a configuration file.
type MigrationResult struct {
	// Output is the migrated file. It is empty when Refusals is not.
	Output  []byte
	Actions []MigrationAction
	// Refusals names every retired key a human has to decide, with the reason.
	// A refusal is total: the file is left alone rather than half-migrated, so
	// that what `config check` then reports is the whole remaining edit.
	Refusals []string
}

// Migrate applies the mechanical half of the retirement table to a
// configuration file: it deletes a retired key and writes its value under the
// path that replaced it, preserving the value the operator chose. It never
// changes a value, and never fills in a key that is merely absent — an omitted
// key already takes its built-in default at load.
//
// It refuses as a whole if any retired key present needs judgement, and it
// refuses to hand back output that the loader would reject, so a file this
// wrote always passes `halro config check`.
func Migrate(source []byte) (MigrationResult, error) {
	var root yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(source))
	if err := decoder.Decode(&root); err != nil {
		return MigrationResult{}, fmt.Errorf("parse config: %w", err)
	}
	// A flow document may need rewriting as a whole. Re-encoding only its
	// first node must never discard a second document or a broken suffix.
	if err := decoder.Decode(&yaml.Node{}); err != io.EOF {
		return MigrationResult{}, fmt.Errorf("migration requires a single YAML document")
	}
	found := findRetired(&root)
	declared, err := declaredVersion(&root)
	if err != nil {
		return MigrationResult{}, err
	}
	if len(found) == 0 && declared == SchemaVersion {
		return MigrationResult{Output: source}, nil
	}

	var result MigrationResult
	if declared > SchemaVersion {
		result.Refusals = append(result.Refusals, fmt.Sprintf(
			"version is %d and this Halro only knows %d: the file was written by a newer Halro, "+
				"and nothing here can migrate a shape it has never seen backwards",
			declared, SchemaVersion))
		return result, nil
	}
	for _, retirement := range found {
		if retirement.Judgement != "" {
			result.Refusals = append(result.Refusals, fmt.Sprintf(
				"%s is now %s, but %s", retirement.Path, retirement.ReplacedBy, retirement.Judgement))
		}
	}
	result.Refusals = append(result.Refusals, conflictingMoves(&root, found)...)
	if len(result.Refusals) > 0 {
		return result, nil
	}

	newline := "\n"
	if bytes.Contains(source, []byte("\r\n")) && bytes.Count(source, []byte("\r\n")) == bytes.Count(source, []byte("\n")) {
		newline = "\r\n"
		source = bytes.ReplaceAll(source, []byte("\r\n"), []byte("\n"))
	}
	lines := splitLines(source)
	edits, err := planEdits(&root, lines, found, declared)
	if err != nil {
		return MigrationResult{}, err
	}
	// Descending, so an earlier edit's line numbers stay valid.
	slices.Reverse(edits)
	for _, edit := range edits {
		// The CLI preview should only show the changed part of the section.
		removed, added := lines[edit.start-1:edit.end], edit.replacement
		for len(removed) > 0 && len(added) > 0 && removed[0] == added[0] {
			removed, added = removed[1:], added[1:]
		}
		for len(removed) > 0 && len(added) > 0 && removed[len(removed)-1] == added[len(added)-1] {
			removed, added = removed[:len(removed)-1], added[:len(added)-1]
		}
		result.Actions = append(result.Actions, MigrationAction{
			Description: edit.description,
			Removed:     slices.Clone(removed),
			Added:       slices.Clone(added),
		})
		rest := append(append([]string(nil), edit.replacement...), lines[edit.end:]...)
		lines = append(lines[:edit.start-1], rest...)
	}

	output := []byte(strings.Join(lines, newline))
	if len(source) > 0 && source[len(source)-1] == '\n' {
		output = append(output, newline...)
	}
	// Loading alone cannot distinguish a dropped setting from an omission
	// that intentionally selects the default. Compare against the edited
	// tree as well, before the CLI receives anything it could write.
	var written yaml.Node
	if err := yaml.Unmarshal(output, &written); err != nil || !sameYAMLValues(&root, &written) {
		return MigrationResult{}, fmt.Errorf("cannot safely preserve the YAML settings during migration. Expand the affected mappings and retry")
	}
	if err := loadsAfterMigration(output); err != nil {
		return MigrationResult{}, fmt.Errorf("the migrated configuration would not load, so none of it was written: %w", err)
	}
	result.Output = output
	return result, nil
}

// declaredVersion reads the file's own `version`, which says which shape of
// configuration it is. A file that declares none is not a shape any release
// shipped, and inventing one would be guessing at what the rest of the file
// means — so it is refused rather than repaired.
func declaredVersion(root *yaml.Node) (int, error) {
	key, value := lookupPath(root, "version")
	if key == nil {
		return 0, fmt.Errorf("the configuration declares no `version`, so there is no shape to "+
			"migrate from: add `version: %d` if it came from a release older than this one, or "+
			"`version: %d` if it is current", SchemaVersion-1, SchemaVersion)
	}
	if value.Kind != yaml.ScalarNode || value.Tag != "!!int" {
		return 0, fmt.Errorf("the configuration's `version` is %q, which is not a schema version", value.Value)
	}
	version, parseErr := strconv.Atoi(value.Value)
	if parseErr != nil || version <= 0 {
		return 0, fmt.Errorf("the configuration's `version` is %q, which is not a schema version", value.Value)
	}
	return version, nil
}

// loadsAfterMigration is the guarantee that a file this wrote passes
// `halro config check`. The two host-facing gates are relaxed: whether a
// listener may bind and whether a public gateway is allowed are facts about the
// deployment, unchanged by moving a key, and refusing on them would blame the
// migration for something it did not do. Everything else — a moved value now
// out of range against a key it never had to agree with before — is exactly
// what this must catch before writing.
func loadsAfterMigration(output []byte) error {
	cfg, err := Decode(bytes.NewReader(output))
	if err != nil {
		return err
	}
	if err := cfg.Normalize(); err != nil {
		return err
	}
	return cfg.Validate(LoadOptions{AllowInsecurePublicGateway: true, SkipListenerValidation: true})
}

// edit is one contiguous line range replaced by zero or more lines. Deletion
// and the block that replaces it are the same operation so that the new section
// lands where the old one was, keeping the annotated file's grouping and the
// diff local.
type edit struct {
	start, end  int // inclusive, 1-indexed
	replacement []string
	description string
}

// conflictingMoves names every retired key whose destination the operator has
// already set by hand. Writing the value across would produce a duplicate key,
// and picking a winner would be choosing between two values a human wrote.
func conflictingMoves(root *yaml.Node, found []Retirement) []string {
	var conflicts []string
	for _, retirement := range found {
		if retirement.ReplacedBy == "" {
			continue
		}
		oldKey, oldValue := lookupPath(root, retirement.Path)
		if oldKey == nil || oldValue.Kind != yaml.ScalarNode {
			continue
		}
		if newKey, _ := lookupPath(root, retirement.ReplacedBy); newKey != nil {
			conflicts = append(conflicts, fmt.Sprintf(
				"%s is now %s, and both are set. Delete whichever is not the value you want; "+
					"nothing here can choose between two values a person wrote",
				retirement.Path, retirement.ReplacedBy))
		}
	}
	return conflicts
}

// An inherited setting can already occupy a destination that lookupPath
// cannot see. Editing an anchored mapping can change a second setting via
// an alias. Only require explicit keys on the mappings we need to edit.
func checkMigrationMapping(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode || node.Anchor != "" {
		return fmt.Errorf("cannot safely migrate line %d. Expand the mapping without YAML anchors", node.Line)
	}
	seen := make(map[string]bool)
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind != yaml.ScalarNode || key.ShortTag() == "!!merge" || seen[key.Value] {
			return fmt.Errorf("cannot safely migrate line %d. Use explicit, unique YAML keys", key.Line)
		}
		seen[key.Value] = true
	}
	return nil
}

// Removing a nested anchor can silently rebind a later alias to an earlier
// anchor with the same name. Follow the syntax tree, never alias pointers.
func containsYAMLAnchor(node *yaml.Node) bool {
	return node.Anchor != "" || slices.ContainsFunc(node.Content, containsYAMLAnchor)
}

// planEdits applies changes to key/value pairs, tracking the top-level sections that
// need rendering. A flow mapping can put every key on the same line.
func planEdits(root *yaml.Node, lines []string, found []Retirement, declared int) ([]edit, error) {
	mapping := root.Content[0]
	if err := checkMigrationMapping(mapping); err != nil {
		return nil, err
	}
	before := slices.Clone(mapping.Content)
	changed := make(map[*yaml.Node]string)

	// Collect the values before removing their containing sections. Keep
	// scalars as YAML nodes so quoting and types survive the move.
	moves := make(map[string][]*yaml.Node)
	for _, retirement := range found {
		if retirement.ReplacedBy == "" {
			continue
		}
		key, value := lookupPath(root, retirement.Path)
		parent, leaf := splitPath(retirement.ReplacedBy)
		if parent == "" && value.Kind == yaml.MappingNode {
			if err := checkMigrationMapping(value); err != nil {
				return nil, err
			}
			continue
		}
		if parent == "" || value.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("cannot safely move %s to %s. Use explicit scalar values", retirement.Path, retirement.ReplacedBy)
		}
		renamed := *key
		renamed.Value = leaf
		moves[parent] = append(moves[parent], &renamed, value)
	}

	for _, retirement := range found {
		key, value := lookupPath(root, retirement.Path)
		if key == nil {
			continue // Its enclosing section was already removed.
		}
		parent, _ := splitPath(retirement.Path)
		section, container := key, mapping
		if parent != "" {
			section, container = lookupPath(root, parent)
			if err := checkMigrationMapping(container); err != nil {
				return nil, err
			}
		}
		if key.Anchor != "" || containsYAMLAnchor(value) {
			return nil, fmt.Errorf("cannot safely remove %s. Expand its YAML anchors and retry", retirement.Path)
		}
		target := retirement.ReplacedBy
		if target != "" && value.Kind == yaml.MappingNode && len(moves[target]) != len(value.Content) {
			return nil, fmt.Errorf("cannot safely move every setting in %s. Review its keys before retrying", retirement.Path)
		}
		if len(moves[target]) > 0 {
			if existing, _ := lookupPath(root, target); existing == nil {
				// Reuse the old section's position for the new one.
				changed[key] = fmt.Sprintf("replace %s with %s, carrying its values", retirement.Path, target)
				key.Value = target
				*value = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: moves[target]}
				delete(moves, target)
				continue
			}
		}
		i := slices.Index(container.Content, key)
		container.Content = slices.Delete(container.Content, i, i+2)
		changed[section] = "remove " + retirement.Path
	}

	for parent, entries := range moves {
		key, destination := lookupPath(root, parent)
		if destination == nil {
			return nil, fmt.Errorf("cannot find a section for %s", parent)
		}
		if err := checkMigrationMapping(destination); err != nil {
			return nil, err
		}
		destination.Content = append(destination.Content, entries...)
		changed[key] = fmt.Sprintf("write %d value(s) into the existing %s", len(entries)/2, parent)
	}
	if declared != SchemaVersion {
		key, value := lookupPath(root, "version")
		if value.Anchor != "" {
			return nil, fmt.Errorf("cannot safely advance version. Expand its YAML anchor and retry")
		}
		value.Value = strconv.Itoa(SchemaVersion)
		changed[key] = fmt.Sprintf("advance the schema version from %d to %d", declared, SchemaVersion)
	}
	if mapping.Style&yaml.FlowStyle != 0 {
		rendered, err := renderSection(root)
		if err != nil {
			return nil, err
		}
		return []edit{{start: 1, end: len(lines), replacement: rendered, description: "migrate the flow-style configuration"}}, nil
	}

	// Leave unrelated blocks and comments byte-for-byte alone. The next
	// top-level key bounds a section even if a closing brace is unindented.
	var edits []edit
	for i := 0; i < len(before); i += 2 {
		key := before[i]
		description, touched := changed[key]
		if !touched {
			continue
		}
		end := len(lines)
		if i+2 < len(before) {
			end = before[i+2].Line - 1
		}
		if key.Line > end || end > len(lines) || key.Column != 1 {
			return nil, fmt.Errorf("cannot safely edit line %d. Expand the top-level mapping and retry", key.Line)
		}
		for end > key.Line {
			line := strings.TrimSpace(lines[end-1])
			if line != "" && !strings.HasPrefix(line, "#") && line != "..." {
				break
			}
			end--
		}
		change := edit{start: key.Line, end: end, description: description}
		if slices.Contains(mapping.Content, key) {
			localKey := *key
			localKey.HeadComment, localKey.FootComment = "", ""
			section := yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{&localKey, before[i+1]}}
			rendered, err := renderSection(&section)
			if err != nil {
				return nil, err
			}
			change.replacement = rendered
		}
		edits = append(edits, change)
	}
	return edits, nil
}

func renderSection(node *yaml.Node) ([]string, error) {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(node); err != nil {
		return nil, fmt.Errorf("render migrated YAML: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("finish migrated YAML: %w", err)
	}
	return splitLines(buf.Bytes()), nil
}

// Ignore presentation changes. Retain tags, values, aliases and ordering.
func sameYAMLValues(a, b *yaml.Node) bool {
	if a.Kind != b.Kind || a.ShortTag() != b.ShortTag() || a.Value != b.Value || a.Anchor != b.Anchor || len(a.Content) != len(b.Content) {
		return false
	}
	for i := range a.Content {
		if !sameYAMLValues(a.Content[i], b.Content[i]) {
			return false
		}
	}
	return true
}

func splitPath(path string) (parent, leaf string) {
	index := strings.LastIndex(path, ".")
	if index < 0 {
		return "", path
	}
	return path[:index], path[index+1:]
}

func splitLines(source []byte) []string {
	text := strings.TrimSuffix(string(source), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// refuseRetiredKeys is the refusal Decode runs before the strict decode.
func refuseRetiredKeys(source []byte) error {
	var root yaml.Node
	if err := yaml.Unmarshal(source, &root); err != nil {
		// Not YAML at all is the strict decoder's error to report, not this one's.
		return nil
	}
	found := findRetired(&root)
	if len(found) == 0 {
		return nil
	}
	migratable := true
	for _, retirement := range found {
		if retirement.Judgement != "" {
			migratable = false
		}
	}
	return &RetiredKeyError{Found: found, Migratable: migratable}
}
