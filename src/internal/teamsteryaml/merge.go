package teamsteryaml

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// MergePreserving renders cfg over an existing teamster.yaml without losing
// anything the schema does not model. The installer used to re-marshal the
// typed Config struct and write the result, so every key an operator (or a
// later teamster version, or mergeBackupSection) had added that the struct
// did not carry — log_level, backup:, an extra key under a known section —
// vanished on upgrade. 8e8cf92 patched that for mailbox: alone; this is the
// general fix, honouring CLAUDE.md's "installer must merge non-destructively".
//
// prior is the existing file's bytes (nil or empty for a fresh install). The
// result is the prior document with the schema's keys made authoritative
// from cfg: known scalars and sequences take cfg's value, known mappings are
// merged recursively, and a known key cfg omits (an omitempty field left at
// its zero value) is deleted, so unsetting relay.target really unsets it.
// Keys the schema does not know, at any depth, are left exactly where they
// were. Comments and key order of the prior document are kept because the
// prior node tree is what gets re-encoded; keys new to this install are
// appended at the end of their mapping. An unparseable prior falls back to a
// plain marshal of cfg, the pre-existing behaviour, so a corrupt file never
// blocks an install.
//
// "Known" is read off cfg's type: every yaml-tagged struct field, with map
// fields contributing their key set dynamically. That makes the caller
// responsible for carrying hand-set known values forward into cfg (the
// installer's buildYAMLConfig does, from the prior file); a known key that
// is not carried is, by this rule, removed.
func MergePreserving(prior []byte, cfg interface{}) ([]byte, error) {
	fresh, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	if len(bytes.TrimSpace(prior)) == 0 {
		return fresh, nil
	}

	var dst yaml.Node
	if err := yaml.Unmarshal(prior, &dst); err != nil {
		return fresh, nil
	}
	var src yaml.Node
	if err := yaml.Unmarshal(fresh, &src); err != nil {
		return nil, fmt.Errorf("re-parse marshaled config: %w", err)
	}

	dstRoot, srcRoot := documentRoot(&dst), documentRoot(&src)
	if dstRoot == nil || dstRoot.Kind != yaml.MappingNode || srcRoot == nil || srcRoot.Kind != yaml.MappingNode {
		return fresh, nil
	}
	mergeMapping(dstRoot, srcRoot, schemaOf(reflect.TypeOf(cfg)))

	out, err := yaml.Marshal(&dst)
	if err != nil {
		return nil, fmt.Errorf("marshal merged config: %w", err)
	}
	return out, nil
}

// schema is the set of keys the typed config knows at one mapping level.
// fields maps a yaml key to the schema of its value (nil for a leaf). A
// map-typed level is dynamic: every key is known, because cfg's map carries
// exactly the keys that should exist, and each shares the elem schema (nil
// when the map's values are leaves).
type schema struct {
	fields  map[string]*schema
	dynamic bool
	elem    *schema
}

func (s *schema) child(key string) *schema {
	if s == nil {
		return nil
	}
	if s.dynamic {
		return s.elem
	}
	return s.fields[key]
}

// knows reports whether key is authoritative from cfg at this level.
func (s *schema) knows(key string) bool {
	if s == nil {
		return false
	}
	if s.dynamic {
		return true
	}
	_, ok := s.fields[key]
	return ok
}

// schemaOf builds the schema for a struct, pointer-to-struct or map type by
// reading its yaml tags the way yaml.v3 does: the tag name, or the
// lower-cased field name when untagged; "-" skips the field; ",inline"
// hoists an embedded struct's fields into this level; ",omitempty" and
// ",flow" do not affect the key set. Any other option is unsupported and
// reported by checkSchemaTags, which TestConfigSchemaTagsAreSupported runs
// over Config so an unusual tag fails the suite instead of mis-classifying
// a key at install time.
func schemaOf(t reflect.Type) *schema {
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil {
		return nil
	}
	switch t.Kind() {
	case reflect.Map:
		return &schema{dynamic: true, elem: schemaOf(t.Elem()), fields: map[string]*schema{}}
	case reflect.Struct:
		s := &schema{fields: map[string]*schema{}}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue
			}
			name, opts := parseYAMLTag(f)
			if name == "-" {
				continue
			}
			if opts["inline"] {
				if inner := schemaOf(f.Type); inner != nil {
					for k, v := range inner.fields {
						s.fields[k] = v
					}
				}
				continue
			}
			s.fields[name] = schemaOf(f.Type)
		}
		return s
	default:
		return nil
	}
}

func parseYAMLTag(f reflect.StructField) (string, map[string]bool) {
	parts := strings.Split(f.Tag.Get("yaml"), ",")
	name := parts[0]
	if name == "" {
		name = strings.ToLower(f.Name)
	}
	opts := map[string]bool{}
	for _, o := range parts[1:] {
		opts[o] = true
	}
	return name, opts
}

// checkSchemaTags walks t and returns one line per yaml tag schemaOf cannot
// be trusted with: an option it does not know, inline on something other
// than a struct or map, or a duplicate key at one level (two fields, or an
// inlined field colliding with a sibling). Empty means schemaOf's reading of
// t is faithful to yaml.v3's.
func checkSchemaTags(t reflect.Type) []string {
	var issues []string
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type, path string)
	walk = func(t reflect.Type, path string) {
		for t != nil && t.Kind() == reflect.Ptr {
			t = t.Elem()
		}
		if t == nil || seen[t] {
			return
		}
		switch t.Kind() {
		case reflect.Map:
			if t.Key().Kind() != reflect.String {
				issues = append(issues, path+": map keyed by "+t.Key().String()+", schema needs string keys")
			}
			walk(t.Elem(), path+".*")
			return
		case reflect.Slice, reflect.Array:
			return
		case reflect.Struct:
		default:
			return
		}
		seen[t] = true
		keys := map[string]string{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue
			}
			name, opts := parseYAMLTag(f)
			for o := range opts {
				switch o {
				case "omitempty", "flow", "inline":
				default:
					issues = append(issues, path+"."+f.Name+": unsupported yaml tag option "+o)
				}
			}
			if name == "-" {
				continue
			}
			if opts["inline"] {
				ft := f.Type
				for ft.Kind() == reflect.Ptr {
					ft = ft.Elem()
				}
				if ft.Kind() != reflect.Struct {
					issues = append(issues, path+"."+f.Name+": inline on "+ft.Kind().String()+" is not modelled")
					continue
				}
				for k := range schemaOf(ft).fields {
					if prev, dup := keys[k]; dup {
						issues = append(issues, path+": key "+k+" from inlined "+f.Name+" collides with "+prev)
					}
					keys[k] = f.Name
				}
				walk(ft, path+"."+f.Name)
				continue
			}
			if prev, dup := keys[name]; dup {
				issues = append(issues, path+": key "+name+" declared by both "+prev+" and "+f.Name)
			}
			keys[name] = f.Name
			walk(f.Type, path+"."+name)
		}
	}
	walk(t, "Config")
	return issues
}

func documentRoot(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.DocumentNode {
		if len(n.Content) == 0 {
			return nil
		}
		return n.Content[0]
	}
	return n
}

// mergeMapping applies every key of src onto dst in place, then removes the
// keys dst has that src lacks when sch knows them. dst's own nodes (and so
// their comments and positions) are reused wherever possible.
func mergeMapping(dst, src *yaml.Node, sch *schema) {
	for i := 0; i+1 < len(src.Content); i += 2 {
		srcKey, srcVal := src.Content[i], src.Content[i+1]
		idx := findKey(dst, srcKey.Value)
		if idx < 0 {
			dst.Content = append(dst.Content, srcKey, srcVal)
			continue
		}
		dstVal := dst.Content[idx+1]
		if dstVal.Kind == yaml.MappingNode && srcVal.Kind == yaml.MappingNode {
			mergeMapping(dstVal, srcVal, sch.child(srcKey.Value))
			continue
		}
		replaceValue(dstVal, srcVal)
	}

	kept := dst.Content[:0]
	for i := 0; i+1 < len(dst.Content); i += 2 {
		key := dst.Content[i].Value
		if findKey(src, key) < 0 && sch.knows(key) {
			continue
		}
		kept = append(kept, dst.Content[i], dst.Content[i+1])
	}
	dst.Content = kept
}

func findKey(m *yaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// replaceValue overwrites dst's content with src's while keeping dst's
// comments, so `port: 9125 # picked by findFreePort` keeps its note when the
// port changes. Aliases and anchors are not carried: the installer never
// writes them and the struct marshal cannot produce them.
func replaceValue(dst, src *yaml.Node) {
	head, line, foot := dst.HeadComment, dst.LineComment, dst.FootComment
	*dst = *src
	if dst.HeadComment == "" {
		dst.HeadComment = head
	}
	if dst.LineComment == "" {
		dst.LineComment = line
	}
	if dst.FootComment == "" {
		dst.FootComment = foot
	}
}
