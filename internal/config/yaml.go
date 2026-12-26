package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// decodeYAML returns the plain values of a file, and a function that returns
// the line of a key, or 0 if it is not known.
func decodeYAML(data []byte) (any, func(path []any) int, error) {
	document, extra, err := parseYAML(data)
	if err != nil {
		return nil, nil, yamlSyntaxError(data, err)
	}
	if extra != nil {
		return nil, nil, extra
	}
	if len(document.Content) == 0 {
		return nil, nil, nil // The file is empty
	}
	top := document.Content[0]
	// Aliases still refer to anchors in the parts that this removes
	if top.Kind == yaml.MappingNode {
		var kept []*yaml.Node
		for i := 0; i+1 < len(top.Content); i += 2 {
			if !strings.HasPrefix(resolveAlias(top.Content[i]).Value, extensionPrefix) {
				kept = append(kept, top.Content[i], top.Content[i+1])
			}
		}
		top.Content = kept
	}
	if err := checkYAML(top); err != nil {
		return nil, nil, err
	}

	var root any
	if err := document.Decode(&root); err != nil {
		// The message can quote the file. checkYAML finds what has a line.
		if strings.Contains(err.Error(), "excessive aliasing") {
			return nil, nil, errors.New("too many aliases")
		}
		return nil, nil, errors.New("invalid value")
	}
	root = normalizeRoot(root)

	// Backend settings and variables are text, which can be written like a number,
	// boolean or date. Plain values do not keep how it was written.
	var texts struct {
		Backends yamlBackends
		Pools    yamlPools
	}
	// Anything that is not text is an error in the plain values already
	_ = document.Decode(&texts)
	if object, ok := root.(map[string]any); ok {
		for i, backend := range entriesOf(object, "backends") {
			if _, ok := backend["settings"].(map[string]any); ok && i < len(texts.Backends) {
				backend["settings"] = texts.Backends[i]
			}
		}
		for i, pool := range entriesOf(object, "pools") {
			if env := envOf(pool); env != nil && i < len(texts.Pools) {
				if value, ok := env[noName]; ok { // The parser leaves it out of a map of texts
					texts.Pools[i][noName] = value
				}
				pool["instance"].(map[string]any)["env"] = texts.Pools[i]
			}
		}
	}
	return root, func(path []any) int { return yamlKeyLine(top, path) }, nil
}

// yamlDocumentStart is the error for text after the end of a document that does
// not start with ---. It has the number of the line before, or none for 0.
var yamlDocumentStart = regexp.MustCompile(`^yaml: (?:line (\d+): )?did not find expected <document start>$`)

// parseYAML returns the first document of a file, which has no content if the
// file is empty. If anything follows it, extra says where. One empty document
// can follow, since --- at the end of a file starts it.
func parseYAML(data []byte) (first *yaml.Node, extra, err error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	first = new(yaml.Node)
	if err := decoder.Decode(first); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	for more := range 2 {
		var next yaml.Node
		err := decoder.Decode(&next)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if m := yamlDocumentStart.FindStringSubmatch(err.Error()); m != nil {
				// A wrong indentation or bracket also ends the document
				before, _ := strconv.Atoi(m[1])
				return first, fmt.Errorf("line %d: the settings end before this, check the indentation and brackets", before+1), nil
			}
			return nil, nil, err
		}
		value := next.Content[0]
		empty := value.Kind == yaml.ScalarNode && value.Value == "" && value.Style == 0 && value.Anchor == ""
		if !empty || more > 0 {
			return first, fmt.Errorf("line %d: this is after the end of the first document, and a file can have only one", next.Line), nil
		}
	}
	return first, nil, nil
}

// yamlBackends has the settings of each backend, as they are written.
type yamlBackends []map[string]any

func (b *yamlBackends) UnmarshalYAML(node *yaml.Node) error {
	for _, entry := range node.Content {
		var backend struct {
			Settings map[string]yamlText `yaml:"settings"`
		}
		// Anything that is not text is an error in the plain values already
		_ = entry.Decode(&backend)
		*b = append(*b, textValues(backend.Settings))
	}
	return nil
}

// yamlPools has the variables of each pool, as they are written.
type yamlPools []map[string]any

func (p *yamlPools) UnmarshalYAML(node *yaml.Node) error {
	for _, entry := range node.Content {
		var pool struct {
			Instance struct {
				Env map[string]yamlText `yaml:"env"`
			} `yaml:"instance"`
		}
		// Anything that is not text is an error in the plain values already
		_ = entry.Decode(&pool)
		*p = append(*p, textValues(pool.Instance.Env))
	}
	return nil
}

// noName is what normalize makes of the name ~ or null.
const noName = "<nil>"

func textValues(texts map[string]yamlText) map[string]any {
	values := make(map[string]any, len(texts))
	for name, text := range texts {
		values[name] = text.value
	}
	return values
}

// yamlText is the text of a value, nil if it has none, or a list if the value
// cannot be text.
type yamlText struct{ value any }

func (t *yamlText) UnmarshalYAML(node *yaml.Node) error {
	var text string
	if node.Kind != yaml.ScalarNode || node.Decode(&text) != nil {
		t.value = []any{}
		return nil
	}
	t.value = text
	return nil
}

const (
	// maxSectionKeys limits the settings of one section, since the parser
	// compares each key with all others.
	maxSectionKeys = 1000
	// maxAliasSize limits what aliases add to a file, in bytes of text. Each
	// value also counts as yamlValueSize.
	maxAliasSize  = 4 << 20
	yamlValueSize = 64
)

// yamlChecker looks for what the parser would report with a part of the file
// or without a line, or what would take it too long.
type yamlChecker struct {
	sizes      map[*yaml.Node]int // Of anchors, or -1 while it is computed
	added      int                // What aliases add
	duplicates []string
	more       int
}

func checkYAML(top *yaml.Node) error {
	c := yamlChecker{sizes: make(map[*yaml.Node]int)}
	if _, err := c.size(top); err != nil {
		return err
	}
	if c.more > 0 {
		c.duplicates = append(c.duplicates, fmt.Sprintf("and %d more", c.more))
	}
	if len(c.duplicates) > 0 {
		return errors.New(strings.Join(c.duplicates, "\n"))
	}
	return nil
}

func yamlError(node *yaml.Node, message string) error {
	return fmt.Errorf("line %d: %s", node.Line, message)
}

// size returns the size of a value once its aliases are replaced. It visits
// every anchor only once.
func (c *yamlChecker) size(node *yaml.Node) (int, error) {
	if node.Kind == yaml.AliasNode {
		size, ok := c.sizes[node.Alias]
		if size < 0 {
			return 0, yamlError(node, "the anchor contains itself")
		}
		if !ok {
			var err error
			if size, err = c.size(node.Alias); err != nil {
				return 0, err
			}
		}
		if c.added += size; c.added > maxAliasSize {
			return 0, yamlError(node, "too many aliases, or aliases of large values")
		}
		return size, nil
	}
	if node.Anchor != "" {
		if size, ok := c.sizes[node]; ok {
			return size, nil
		}
		c.sizes[node] = -1
	}

	size := yamlValueSize + len(node.Value)
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Style&yaml.TaggedStyle == 0 {
			break // Every other value is valid
		}
		var value any
		if node.Decode(&value) != nil {
			return 0, yamlError(node, "the value does not fit its tag")
		}
		if text, ok := value.(string); ok && !utf8.ValidString(text) {
			return 0, yamlError(node, "the value of !!binary must be text in UTF-8")
		}
	case yaml.MappingNode:
		if err := c.checkKeys(node); err != nil {
			return 0, err
		}
	}
	for _, child := range node.Content {
		childSize, err := c.size(child)
		if err != nil {
			return 0, err
		}
		size += childSize
	}
	if node.Anchor != "" {
		c.sizes[node] = size
	}
	return size, nil
}

func (c *yamlChecker) checkKeys(mapping *yaml.Node) error {
	if len(mapping.Content)/2 > maxSectionKeys {
		return yamlError(mapping, fmt.Sprintf("a section can have at most %d settings", maxSectionKeys))
	}
	type keyID struct {
		kind  yaml.Kind
		value string
	}
	lines := make(map[keyID]int)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, value := mapping.Content[i], mapping.Content[i+1]
		if resolveAlias(key).Kind != yaml.ScalarNode {
			return yamlError(key, "a name must be text")
		}
		if resolveAlias(key).ShortTag() == "!!binary" {
			// It is compared as it is written, but stands for another name
			return yamlError(key, "a name cannot be !!binary")
		}
		if isMerge(key) && !canMerge(value) {
			return yamlError(key, "<< needs a section, such as the alias *name")
		}
		id := keyID{yaml.ScalarNode, resolveAlias(key).Value}
		first, ok := lines[id]
		if key.Kind == yaml.AliasNode {
			// The parser refuses an alias that is there twice, also if its
			// anchor has another text by then
			alias := keyID{yaml.AliasNode, key.Value}
			if !ok {
				first, ok = lines[alias]
			}
			if !ok {
				lines[alias] = key.Line
			}
		}
		switch {
		case !ok:
			lines[id] = key.Line
		case len(c.duplicates) < maxProblems:
			c.duplicates = append(c.duplicates, fmt.Sprintf("line %d: the same key is already in line %d", key.Line, first))
		default:
			c.more++
		}
	}
	return nil
}

func resolveAlias(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

func isMerge(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.ShortTag() == "!!merge"
}

func canMerge(value *yaml.Node) bool {
	if value.Kind != yaml.SequenceNode {
		return resolveAlias(value).Kind == yaml.MappingNode
	}
	for _, entry := range value.Content {
		if resolveAlias(entry).Kind != yaml.MappingNode {
			return false
		}
	}
	return true
}

// yamlKeyLine returns the line of the key that a path ends with.
func yamlKeyLine(node *yaml.Node, path []any) int {
	line := 0
	for _, element := range path {
		node = resolveAlias(node)
		if index, ok := element.(int); ok {
			if node.Kind != yaml.SequenceNode || index >= len(node.Content) {
				return 0
			}
			node = node.Content[index]
			continue
		}
		key, value := findYAMLKey(node, element.(string))
		if key == nil {
			return 0
		}
		node, line = value, key.Line
	}
	return line
}

func findYAMLKey(section *yaml.Node, name string) (key, value *yaml.Node) {
	section = resolveAlias(section)
	if section.Kind != yaml.MappingNode {
		return nil, nil
	}
	var merged *yaml.Node
	for i := 0; i+1 < len(section.Content); i += 2 {
		key, value := section.Content[i], section.Content[i+1]
		if isMerge(key) {
			merged = value
		} else if resolveAlias(key).Value == name {
			return key, value
		}
	}
	if merged == nil {
		return nil, nil
	}
	if merged.Kind != yaml.SequenceNode {
		return findYAMLKey(merged, name)
	}
	for _, entry := range merged.Content {
		if key, value := findYAMLKey(entry, name); key != nil {
			return key, value
		}
	}
	return nil, nil
}

var (
	yamlLine          = regexp.MustCompile(`^yaml: line \d+: `)
	yamlUnknownAnchor = regexp.MustCompile(`(?s)^yaml: unknown anchor '(.*)' referenced$`)
)

// yamlSyntaxError replaces an error that quotes the file, and adds the line
// number to one without it.
func yamlSyntaxError(data []byte, err error) error {
	text := err.Error()
	if m := yamlUnknownAnchor.FindStringSubmatch(text); m != nil {
		const message = "the alias refers to an anchor that does not exist"
		if line := unknownAnchorLine(data, m[1], text); line > 0 {
			return fmt.Errorf("line %d: %s", line, message)
		}
		return errors.New(message)
	}
	// The other messages do not quote the file
	if yamlLine.MatchString(text) {
		return errors.New(strings.TrimPrefix(text, "yaml: "))
	}
	return fmt.Errorf("line %d: %s", invalidCharacterLine(data), strings.TrimPrefix(text, "yaml: "))
}

// maxAnchorSearch is the size of the largest file that is parsed again to find
// the line of an alias.
const maxAnchorSearch = 64 << 10

// unknownAnchorLine returns the line of the first alias with a name, or 0 if
// it is not known.
func unknownAnchorLine(data []byte, name, text string) int {
	alias := []byte("*" + name)
	var lines, ends []int // The lines that have the text, which can be a comment
	start, line := 0, 1
	for start < len(data) {
		end := len(data)
		if i := bytes.IndexByte(data[start:], '\n'); i >= 0 {
			end = start + i + 1
		}
		if bytes.Contains(data[start:end], alias) {
			lines, ends = append(lines, line), append(ends, end)
		}
		start, line = end, line+1
	}
	switch {
	case len(lines) == 0 || len(lines) > 1 && len(data) > maxAnchorSearch:
		return 0
	case len(lines) == 1:
		return lines[0]
	}
	// The parser stops at the first one, so the file has the error up to there
	return lines[sort.Search(len(lines)-1, func(i int) bool {
		_, _, err := parseYAML(data[:ends[i]:ends[i]])
		return err != nil && err.Error() == text
	})]
}

// invalidCharacterLine returns the line of the first character that YAML does
// not allow. Without one it returns 1, since the parser only leaves out the
// line of other errors if it is the first one.
func invalidCharacterLine(data []byte) int {
	line := 1
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		switch {
		case r == '\n':
			line++
		case r == utf8.RuneError && size == 1,
			r < ' ' && r != '\t' && r != '\r',
			r >= 0x7F && r < 0xA0 && r != 0x85,
			r == 0xFFFE || r == 0xFFFF:
			return line
		}
		data = data[size:]
	}
	return 1
}
