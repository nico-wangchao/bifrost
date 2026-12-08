package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	"gopkg.in/yaml.v3"
)

// Where a Helm values file keeps what the migration reads and writes.
const (
	yamlRulesKey      = "bifrost.governance.routingRules"
	yamlComplexityKey = "bifrost.governance.complexityAnalyzerConfig"
	yamlRoutersKey    = "bifrost.modelRouters"
)

// yamlDocument is a Helm values file. Its edits replace whole lines, found from the positions the
// YAML parser gives each key, so every comment, blank line and value they do not touch is kept as
// written.
type yamlDocument struct {
	lines []string
	crlf  bool
	decl  *declared

	bifrost    *yaml.Node // the mapping under bifrost, nil when absent
	governance *yaml.Node // the mapping under bifrost.governance, nil when absent
	routers    *yaml.Node // the value of bifrost.modelRouters, nil when absent
	root       *yaml.Node // the file's top mapping
}

// yamlPath is the chain of mappings, each with the index of a key in it, from the top of the
// file down to one key.
type yamlPath []yamlStep

type yamlStep struct {
	mapping *yaml.Node
	index   int // of the key in mapping.Content
}

func (p yamlPath) key() *yaml.Node {
	last := p[len(p)-1]
	return last.mapping.Content[last.index]
}

func (p yamlPath) value() *yaml.Node {
	last := p[len(p)-1]
	return last.mapping.Content[last.index+1]
}

// find returns the path to key in the mapping at the end of p (the top of the file for an empty p).
func (d *yamlDocument) find(p yamlPath, key string) (yamlPath, bool) {
	mapping := d.root
	if len(p) > 0 {
		mapping = p.value()
	}
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, false
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return append(append(yamlPath(nil), p...), yamlStep{mapping: mapping, index: i}), true
		}
	}
	return nil, false
}

func parseYAMLDocument(data []byte) (*yamlDocument, error) {
	var file yaml.Node
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	text := string(data)
	d := &yamlDocument{crlf: strings.Contains(text, "\r\n")}
	d.lines = strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	d.decl = &declared{rulesKey: yamlRulesKey, complexityKey: yamlComplexityKey, routersKey: yamlRoutersKey}
	if len(file.Content) == 0 || file.Content[0].Kind != yaml.MappingNode {
		d.root = &yaml.Node{Kind: yaml.MappingNode}
		return d, nil
	}
	d.root = file.Content[0]
	bifrost, ok := d.find(nil, "bifrost")
	if !ok || bifrost.value().Kind != yaml.MappingNode {
		return d, nil
	}
	d.bifrost = bifrost.value()
	if governance, ok := d.find(bifrost, "governance"); ok && governance.value().Kind == yaml.MappingNode {
		d.governance = governance.value()
		if rules, ok := d.find(governance, "routingRules"); ok {
			d.decl.hasRoutingRules = true
			if err := decodeYAMLAsJSON(rules.value(), &d.decl.rules); err != nil {
				return nil, fmt.Errorf("%s: %w", yamlRulesKey, err)
			}
		}
		if complexity, ok := d.find(governance, "complexityAnalyzerConfig"); ok {
			d.decl.hasComplexity = true
			if complexity.value().Tag != "!!null" {
				d.decl.complexity = &configstore.ComplexityAnalyzerConfig{}
				if err := decodeYAMLAsJSON(complexity.value(), d.decl.complexity); err != nil {
					return nil, fmt.Errorf("%s: %w", yamlComplexityKey, err)
				}
			}
		}
	}
	if routers, ok := d.find(bifrost, "modelRouters"); ok {
		d.routers = routers.value()
		if d.routers.Kind == yaml.SequenceNode {
			for i, item := range d.routers.Content {
				var raw any
				if err := item.Decode(&raw); err != nil {
					return nil, fmt.Errorf("%s[%d]: %w", yamlRoutersKey, i, err)
				}
				data, err := json.Marshal(raw)
				if err != nil {
					return nil, fmt.Errorf("%s[%d]: %w", yamlRoutersKey, i, err)
				}
				router, err := decodeDeclaredRouter(data)
				if err != nil {
					return nil, fmt.Errorf("%s[%d]: %w", yamlRoutersKey, i, err)
				}
				d.decl.routers = append(d.decl.routers, router)
			}
		}
	}
	return d, nil
}

// decodeYAMLAsJSON decodes node into out as config.json would: the chart renders these values into
// config.json unchanged.
func decodeYAMLAsJSON(node *yaml.Node, out any) error {
	var raw any
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (d *yamlDocument) declared() *declared { return d.decl }

// lineEdit replaces lines[start:end] with lines; start == end inserts.
type lineEdit struct {
	start, end int
	lines      []string
}

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// removalRange is blockRange with the comment lines written right above the key at its
// indentation, which describe it and go with it, and with one of the blank lines around it when it
// sits between two, so the lines left keep the file's spacing.
func (d *yamlDocument) removalRange(p yamlPath) (start, end int) {
	start, end = d.blockRange(p)
	keyIndent := p.key().Column - 1
	for start > 0 {
		line := d.lines[start-1]
		if !strings.HasPrefix(strings.TrimSpace(line), "#") || indentOf(line) != keyIndent {
			break
		}
		start--
	}
	if start > 0 && end < len(d.lines) && strings.TrimSpace(d.lines[start-1]) == "" && strings.TrimSpace(d.lines[end]) == "" {
		end++
	}
	return start, end
}

// blockRange is the lines the key at the end of p and its value take: from the key's line to the
// line before the next key at its level or above, less the blank lines and the comments at its
// indentation or less that end it, which belong to whatever follows.
func (d *yamlDocument) blockRange(p yamlPath) (start, end int) {
	key := p.key()
	start = key.Line - 1
	end = len(d.lines)
	for i := len(p) - 1; i >= 0; i-- {
		if step := p[i]; step.index+2 < len(step.mapping.Content) {
			end = step.mapping.Content[step.index+2].Line - 1
			break
		}
	}
	keyIndent := key.Column - 1
	for end > start+1 {
		line := d.lines[end-1]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || (strings.HasPrefix(trimmed, "#") && indentOf(line) <= keyIndent) {
			end--
			continue
		}
		break
	}
	return start, end
}

// unit is one level of the file's indentation, read from how far bifrost's keys sit in from it.
func (d *yamlDocument) unit() int {
	if d.bifrost != nil && len(d.bifrost.Content) > 0 {
		if bifrost, ok := d.find(nil, "bifrost"); ok {
			if n := d.bifrost.Content[0].Column - bifrost.key().Column; n > 0 {
				return n
			}
		}
	}
	return 2
}

func (d *yamlDocument) apply(p *plan) ([]byte, error) {
	bifrost, ok := d.find(nil, "bifrost")
	if !ok {
		return d.join(d.lines), nil
	}
	unit := d.unit()
	var edits []lineEdit

	for index, priority := range p.moved {
		edit, err := d.priorityEdit(index, priority)
		if err != nil {
			return nil, err
		}
		edits = append(edits, edit)
	}

	if len(p.routers) > 0 {
		edit, err := d.routersEdit(bifrost, p.routers, unit)
		if err != nil {
			return nil, err
		}
		edits = append(edits, edit)
	}

	if governance, ok := d.find(bifrost, "governance"); ok && d.governance != nil {
		removed := map[string]bool{"routingRules": true, "complexityAnalyzerConfig": true}
		kept := 0
		for i := 0; i+1 < len(d.governance.Content); i += 2 {
			if !removed[d.governance.Content[i].Value] {
				kept++
			}
		}
		if kept == 0 {
			start, end := d.removalRange(governance)
			edits = append(edits, lineEdit{start: start, end: end})
		} else {
			for key := range removed {
				if path, ok := d.find(governance, key); ok {
					start, end := d.removalRange(path)
					edits = append(edits, lineEdit{start: start, end: end})
				}
			}
		}
	}

	// Applied from the bottom up, so each edit's line numbers still hold; at one line, a removal
	// goes before an insertion, so the insertion is not removed with it.
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start > edits[j].start
		}
		return edits[i].end > edits[j].end
	})
	lines := append([]string(nil), d.lines...)
	for _, edit := range edits {
		next := make([]string, 0, len(lines)-(edit.end-edit.start)+len(edit.lines))
		next = append(next, lines[:edit.start]...)
		next = append(next, edit.lines...)
		lines = append(next, lines[edit.end:]...)
	}
	out := d.join(lines)
	var check yaml.Node
	if err := yaml.Unmarshal(out, &check); err != nil {
		return nil, fmt.Errorf("the edited file is not valid YAML: %w", err)
	}
	return out, nil
}

// priorityEdit rewrites the priority of the index-th router under bifrost.modelRouters.
func (d *yamlDocument) priorityEdit(index, priority int) (lineEdit, error) {
	if d.routers == nil || d.routers.Kind != yaml.SequenceNode || index >= len(d.routers.Content) {
		return lineEdit{}, fmt.Errorf("%s[%d] is not in the file", yamlRoutersKey, index)
	}
	var value *yaml.Node
	if item := d.routers.Content[index]; item.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(item.Content); i += 2 {
			if routing := item.Content[i+1]; item.Content[i].Value == "routing" && routing.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(routing.Content); j += 2 {
					if routing.Content[j].Value == "priority" {
						value = routing.Content[j+1]
					}
				}
			}
		}
	}
	if value == nil || value.Kind != yaml.ScalarNode {
		return lineEdit{}, fmt.Errorf("%s[%d].routing.priority is not in the file", yamlRoutersKey, index)
	}
	line := d.lines[value.Line-1]
	col := value.Column - 1
	width := len(value.Value)
	if value.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		width += 2
	}
	if col+width > len(line) {
		return lineEdit{}, fmt.Errorf("%s[%d].routing.priority is written in a form this tool cannot rewrite", yamlRoutersKey, index)
	}
	rewritten := line[:col] + strconv.Itoa(priority) + line[col+width:]
	return lineEdit{start: value.Line - 1, end: value.Line, lines: []string{rewritten}}, nil
}

// routersEdit adds routers to bifrost.modelRouters: after its last item when it is a list written
// in block form, or by writing the key again with its items and the new ones in block form when it
// is empty, null or written inline. Without the key, it is added as bifrost's last key.
func (d *yamlDocument) routersEdit(bifrost yamlPath, routers []configstore.ModelRouter, unit int) (lineEdit, error) {
	path, ok := d.find(bifrost, "modelRouters")
	if !ok {
		start, end := d.blockRange(bifrost)
		if end <= start+1 && (d.bifrost == nil || len(d.bifrost.Content) == 0) {
			return lineEdit{}, errors.New("bifrost has no keys to add modelRouters beside")
		}
		indent := d.bifrost.Content[0].Column - 1
		items, err := yamlItems(routers, nil, indent+unit, unit)
		if err != nil {
			return lineEdit{}, err
		}
		return lineEdit{start: end, end: end, lines: append([]string{strings.Repeat(" ", indent) + "modelRouters:"}, items...)}, nil
	}
	value := path.value()
	start, end := d.blockRange(path)
	if value.Kind == yaml.SequenceNode && value.Style&yaml.FlowStyle == 0 && len(value.Content) > 0 {
		first := d.lines[value.Content[0].Line-1]
		dash := strings.Index(first, "-")
		if dash < 0 {
			dash = path.key().Column - 1 + unit
		}
		items, err := yamlItems(routers, nil, dash, unit)
		if err != nil {
			return lineEdit{}, err
		}
		return lineEdit{start: end, end: end, lines: items}, nil
	}
	var existing []*yaml.Node
	if value.Kind == yaml.SequenceNode {
		existing = value.Content
	}
	indent := path.key().Column - 1
	items, err := yamlItems(routers, existing, indent+unit, unit)
	if err != nil {
		return lineEdit{}, err
	}
	return lineEdit{start: start, end: end, lines: append([]string{strings.Repeat(" ", indent) + "modelRouters:"}, items...)}, nil
}

// yamlItems writes existing and then routers as block list items whose dash is at indent.
func yamlItems(routers []configstore.ModelRouter, existing []*yaml.Node, indent, unit int) ([]string, error) {
	nodes := append([]*yaml.Node(nil), existing...)
	for _, router := range routers {
		data, err := routerJSON(router)
		if err != nil {
			return nil, err
		}
		var node yaml.Node
		if err := yaml.Unmarshal(data, &node); err != nil {
			return nil, fmt.Errorf("model router %q: %w", router.ID, err)
		}
		nodes = append(nodes, node.Content[0])
	}
	pad := strings.Repeat(" ", indent)
	var lines []string
	for _, node := range nodes {
		blockStyle(node)
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(unit)
		if err := enc.Encode(node); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
		for i, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
			if i == 0 {
				lines = append(lines, pad+"- "+line)
			} else if line == "" {
				lines = append(lines, "")
			} else {
				lines = append(lines, pad+"  "+line)
			}
		}
	}
	return lines, nil
}

// blockStyle writes node and everything in it in block form, letting the encoder quote a string
// only where YAML needs it.
func blockStyle(node *yaml.Node) {
	node.Style = 0
	for _, child := range node.Content {
		blockStyle(child)
	}
}

func (d *yamlDocument) join(lines []string) []byte {
	sep := "\n"
	if d.crlf {
		sep = "\r\n"
	}
	return []byte(strings.Join(lines, sep))
}

func (d *yamlDocument) renderRouters(routers []configstore.ModelRouter) ([]byte, error) {
	items, err := yamlItems(routers, nil, 4, 2)
	if err != nil {
		return nil, err
	}
	return []byte("bifrost:\n  modelRouters:\n" + strings.Join(items, "\n") + "\n"), nil
}
