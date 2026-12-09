package teamsteryaml

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const priorWithExtras = `# teamster.yaml — hand-tuned on this host
hookd:
    mode: systemd
    port: 9125 # chosen by findFreePort on first install
    debug_dump: true
store:
    mode: managed
    dsn: user:pw@tcp(db:3306)/teamster
env: production
log_level: debug
mailbox:
    purge_grace_seconds: 20
# the backup block is appended by the installer and edited by hand since
backup:
    backup_dir: /srv/backups
    schedule: 6h
    retention:
        keep_for: 30d
`

func mergedDoc(t *testing.T, prior string, cfg Config) (string, map[string]interface{}) {
	t.Helper()
	out, err := MergePreserving([]byte(prior), cfg)
	if err != nil {
		t.Fatalf("MergePreserving: %v", err)
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("merged output is not valid yaml: %v\n%s", err, out)
	}
	return string(out), doc
}

func TestMergePreserving_UnknownTopLevelKeysSurvive(t *testing.T) {
	cfg := Config{Hookd: Hookd{Mode: "systemd", Port: 9125}, Env: "production", Mailbox: Mailbox{PurgeGraceSeconds: 20}}
	_, doc := mergedDoc(t, priorWithExtras, cfg)

	if got := doc["log_level"]; got != "debug" {
		t.Errorf("log_level = %v, want debug", got)
	}
	backup, ok := doc["backup"].(map[string]interface{})
	if !ok {
		t.Fatalf("backup section dropped: %v", doc["backup"])
	}
	if backup["schedule"] != "6h" || backup["backup_dir"] != "/srv/backups" {
		t.Errorf("backup section altered: %v", backup)
	}
	if ret, _ := backup["retention"].(map[string]interface{}); ret["keep_for"] != "30d" {
		t.Errorf("nested backup.retention altered: %v", backup["retention"])
	}
}

func TestMergePreserving_UnknownNestedKeyUnderKnownSectionSurvives(t *testing.T) {
	cfg := Config{Hookd: Hookd{Mode: "systemd", Port: 9200}}
	_, doc := mergedDoc(t, priorWithExtras, cfg)

	hookd := doc["hookd"].(map[string]interface{})
	if hookd["debug_dump"] != true {
		t.Errorf("hookd.debug_dump dropped: %v", hookd)
	}
	if hookd["port"] != 9200 {
		t.Errorf("hookd.port = %v, want the new value 9200", hookd["port"])
	}
	if hookd["mode"] != "systemd" {
		t.Errorf("hookd.mode = %v", hookd["mode"])
	}
}

func TestMergePreserving_CommentsAndOrderSurvive(t *testing.T) {
	cfg := Config{Hookd: Hookd{Mode: "systemd", Port: 9200}, Env: "production"}
	out, _ := mergedDoc(t, priorWithExtras, cfg)

	for _, want := range []string{
		"# teamster.yaml — hand-tuned on this host",
		"# chosen by findFreePort on first install",
		"# the backup block is appended by the installer and edited by hand since",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("comment %q lost:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "port: 9200 # chosen by findFreePort") {
		t.Errorf("line comment did not stay attached to the replaced value:\n%s", out)
	}
	if strings.Index(out, "hookd:") > strings.Index(out, "store:") || strings.Index(out, "store:") > strings.Index(out, "env:") {
		t.Errorf("prior key order not kept:\n%s", out)
	}
}

func TestMergePreserving_KnownValuesAreReplaced(t *testing.T) {
	cfg := Config{
		Hookd:   Hookd{Mode: "supervisor", Port: 9125},
		Store:   Store{Mode: "external", DSN: "u:p@tcp(other:3306)/t"},
		Env:     "staging",
		Mailbox: Mailbox{PurgeGraceSeconds: 600},
	}
	_, doc := mergedDoc(t, priorWithExtras, cfg)

	if doc["env"] != "staging" {
		t.Errorf("env = %v, want staging", doc["env"])
	}
	if hookd := doc["hookd"].(map[string]interface{}); hookd["mode"] != "supervisor" {
		t.Errorf("hookd.mode = %v, want supervisor", hookd["mode"])
	}
	if store := doc["store"].(map[string]interface{}); store["dsn"] != "u:p@tcp(other:3306)/t" {
		t.Errorf("store.dsn = %v", store["dsn"])
	}
	if mb := doc["mailbox"].(map[string]interface{}); mb["purge_grace_seconds"] != 600 {
		t.Errorf("mailbox.purge_grace_seconds = %v, want the value cfg carries (600)", mb["purge_grace_seconds"])
	}
}

func TestMergePreserving_NewSectionsAppended(t *testing.T) {
	cfg := Config{Hookd: Hookd{Mode: "systemd", Port: 9125}, MCPScraper: MCPScraper{Enabled: true}}
	out, doc := mergedDoc(t, priorWithExtras, cfg)

	if mcp, _ := doc["mcp-scraper"].(map[string]interface{}); mcp["enabled"] != true {
		t.Errorf("new mcp-scraper section missing: %v", doc["mcp-scraper"])
	}
	if strings.Index(out, "mcp-scraper:") < strings.Index(out, "backup:") {
		t.Errorf("new section should be appended after the prior content:\n%s", out)
	}
}

func TestMergePreserving_FreshInstallIsPlainMarshal(t *testing.T) {
	cfg := Config{Hookd: Hookd{Mode: "systemd", Port: 9125}, Env: "production"}
	want, _ := yaml.Marshal(cfg)
	for _, prior := range []string{"", "   \n"} {
		got, err := MergePreserving([]byte(prior), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("fresh install output differs from yaml.Marshal:\n%s\n---\n%s", got, want)
		}
	}
}

func TestMergePreserving_UnparseablePriorFallsBackToMarshal(t *testing.T) {
	cfg := Config{Hookd: Hookd{Mode: "systemd", Port: 9125}}
	want, _ := yaml.Marshal(cfg)
	got, err := MergePreserving([]byte("hookd: [unclosed\n  port: 1"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("corrupt prior should yield a plain marshal:\n%s", got)
	}
}

func TestMergePreserving_ScalarPriorReplacedByMapping(t *testing.T) {
	cfg := Config{Mailbox: Mailbox{PurgeGraceSeconds: 20}}
	_, doc := mergedDoc(t, "mailbox: ~\nenv: production\n", cfg)
	mb, ok := doc["mailbox"].(map[string]interface{})
	if !ok || mb["purge_grace_seconds"] != 20 {
		t.Errorf("null prior section not replaced by the mapping: %v", doc["mailbox"])
	}
}

func TestMergePreserving_RoundTripsIntoTypedConfig(t *testing.T) {
	cfg := Config{Hookd: Hookd{Mode: "systemd", Port: 9125}, Store: Store{Mode: "managed", DSN: "d"}, Env: "production", Mailbox: Mailbox{PurgeGraceSeconds: 20}}
	out, err := MergePreserving([]byte(priorWithExtras), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var back Config
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatalf("typed re-read failed: %v\n%s", err, out)
	}
	if back.Hookd != cfg.Hookd || back.Store != cfg.Store || back.Env != cfg.Env || back.Mailbox != cfg.Mailbox {
		t.Errorf("typed re-read = %+v, want %+v", back, cfg)
	}
}

// TestMergePreserving_OmittedKnownKeyIsRemoved: keys the schema knows are
// authoritative from cfg, so a known key cfg omits (relay.target left at its
// omitempty zero) is deleted rather than silently sticking.
func TestMergePreserving_OmittedKnownKeyIsRemoved(t *testing.T) {
	prior := "env: production\nrelay:\n    mode: install\n    target: http://hub:9125/event # old hub\n    custom_note: keep me\n"
	cfg := Config{Env: "production", Relay: Relay{Mode: "install"}}
	out, doc := mergedDoc(t, prior, cfg)
	relay, _ := doc["relay"].(map[string]interface{})
	if _, still := relay["target"]; still {
		t.Errorf("relay.target omitted by cfg must be removed: %v\n%s", relay, out)
	}
	if relay["custom_note"] != "keep me" {
		t.Errorf("unknown key under relay must survive: %v", relay)
	}
	if relay["mode"] != "install" {
		t.Errorf("relay.mode = %v", relay["mode"])
	}
}

// TestMergePreserving_OmittedKnownSectionIsRemoved covers a whole omitempty
// section: cfg with a zero Relay writes no relay: key, so the prior one goes.
func TestMergePreserving_OmittedKnownSectionIsRemoved(t *testing.T) {
	prior := "env: production\nrelay:\n    mode: install\n    target: http://hub:9125/event\nlog_level: debug\n"
	_, doc := mergedDoc(t, prior, Config{Env: "production"})
	if _, still := doc["relay"]; still {
		t.Errorf("relay section omitted by cfg must be removed: %v", doc["relay"])
	}
	if doc["log_level"] != "debug" {
		t.Errorf("unknown top-level key must survive the sweep: %v", doc["log_level"])
	}
}

// TestMergePreserving_MapKeysAreAuthoritative: tags is map-typed, so a tag
// cfg no longer carries is removed, while an unknown key inside a tag entry
// the schema does not model is kept.
func TestMergePreserving_MapKeysAreAuthoritative(t *testing.T) {
	prior := "tags:\n    project:\n        category: context\n        cardinality: single\n        owner_note: hand-added\n    retired:\n        category: context\n        cardinality: single\n"
	cfg := Config{Tags: map[string]TagConfig{"project": {Category: "context", Cardinality: "multi"}}}
	_, doc := mergedDoc(t, prior, cfg)
	tags := doc["tags"].(map[string]interface{})
	if _, still := tags["retired"]; still {
		t.Errorf("tag cfg dropped must be removed: %v", tags)
	}
	project := tags["project"].(map[string]interface{})
	if project["cardinality"] != "multi" {
		t.Errorf("tags.project.cardinality = %v, want multi", project["cardinality"])
	}
	if project["owner_note"] != "hand-added" {
		t.Errorf("unknown key inside a tag entry must survive: %v", project)
	}
}

func TestSchemaOfReadsYAMLTags(t *testing.T) {
	s := schemaOf(reflect.TypeOf(Config{}))
	for _, known := range []string{"hookd", "store", "token-scraper", "review-sweep", "mailbox", "clone", "tags", "env", "health-collector"} {
		if !s.knows(known) {
			t.Errorf("schema should know top-level %q", known)
		}
	}
	for _, unknown := range []string{"log_level", "backup", "teammateMode"} {
		if s.knows(unknown) {
			t.Errorf("schema must not know %q", unknown)
		}
	}
	hookd := s.child("hookd")
	if !hookd.knows("mode") || !hookd.knows("port") || hookd.knows("health") || hookd.knows("trace_requests") {
		t.Errorf("hookd schema wrong: %+v", hookd.fields)
	}
	rs := s.child("review-sweep")
	if !rs.knows("notify_hookd") {
		t.Error("omitempty pointer field notify_hookd should be known")
	}
	tagEntry := s.child("tags").child("anything")
	if tagEntry == nil || !tagEntry.knows("category") || tagEntry.knows("owner_note") {
		t.Errorf("map element schema wrong: %+v", tagEntry)
	}
	if s.child("env") != nil || s.child("nope") != nil {
		t.Error("leaves and unknown keys have no child schema")
	}
}

// TestConfigSchemaTagsAreSupported fails when someone adds a field to the
// teamster.yaml schema with a yaml tag schemaOf does not model (an unknown
// option, inline on a non-struct, a duplicate key), so the merge can never
// silently mis-classify a known key as unknown or vice versa.
func TestConfigSchemaTagsAreSupported(t *testing.T) {
	if issues := checkSchemaTags(reflect.TypeOf(Config{})); len(issues) != 0 {
		t.Fatalf("teamsteryaml.Config has yaml tags MergePreserving cannot model:\n  %s", strings.Join(issues, "\n  "))
	}
}

// TestSchemaOfUnusualTags exercises the tag forms yaml.v3 supports that
// Config does not use today, against a synthetic struct, so the reflection
// walk is known to handle them before anyone needs them.
func TestSchemaOfUnusualTags(t *testing.T) {
	type Inner struct {
		Depth int    `yaml:"depth"`
		Skip  string `yaml:"-"`
	}
	type Entry struct {
		Weight int `yaml:"weight,omitempty"`
	}
	type Outer struct {
		Inner    `yaml:",inline"`
		Named    Inner            `yaml:"named"`
		Ptr      *Inner           `yaml:"ptr,omitempty"`
		Entries  map[string]Entry `yaml:"entries"`
		Lists    map[string][]int `yaml:"lists,flow"`
		Untagged string
		hidden   int
	}
	_ = Outer{}.hidden

	if issues := checkSchemaTags(reflect.TypeOf(Outer{})); len(issues) != 0 {
		t.Fatalf("synthetic struct should be fully supported: %v", issues)
	}
	s := schemaOf(reflect.TypeOf(Outer{}))
	if !s.knows("depth") || s.knows("skip") || s.knows("inner") {
		t.Errorf("inline should hoist depth and drop the skipped field: %+v", s.fields)
	}
	if !s.child("named").knows("depth") || s.child("named").knows("skip") {
		t.Errorf("nested struct keys wrong: %+v", s.child("named"))
	}
	if !s.child("ptr").knows("depth") {
		t.Errorf("pointer-to-struct should resolve: %+v", s.child("ptr"))
	}
	if e := s.child("entries").child("any"); e == nil || !e.knows("weight") {
		t.Errorf("map of structs should know the element's fields: %+v", e)
	}
	if !s.child("lists").knows("whatever") || s.child("lists").child("x") != nil {
		t.Errorf("map of slices: every key known, no child schema: %+v", s.child("lists"))
	}
	if !s.knows("untagged") || s.knows("hidden") {
		t.Errorf("untagged exported field lower-cased, unexported dropped: %+v", s.fields)
	}
}

func TestCheckSchemaTagsReportsUnsupportedForms(t *testing.T) {
	type Bad struct {
		A int            `yaml:"a,weird"`
		B int            `yaml:"a"`
		C string         `yaml:"c,inline"`
		D map[int]string `yaml:"d"`
	}
	issues := checkSchemaTags(reflect.TypeOf(Bad{}))
	joined := strings.Join(issues, "\n")
	for _, want := range []string{"unsupported yaml tag option weird", "key a declared by both A and B", "inline on string", "map keyed by int"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing issue %q in:\n%s", want, joined)
		}
	}
}
