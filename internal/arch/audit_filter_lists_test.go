package arch

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// auditValue is an action or a resource type as the code writes it: a string
// literal, or a constant of internal/domain.
const auditValue = `("[^"]+"|domain\.\w+)`

// The ways the code names an audit row's action and its resource type. A new
// way, such as another helper or a variable with another name, must be added
// here: the scan does not see it otherwise.
var (
	auditActionSites = []*regexp.Regexp{
		regexp.MustCompile(`\bAction:\s*` + auditValue),
		regexp.MustCompile(`\baction :?= ` + auditValue),
		// A helper that takes the action after ctx and tx.
		regexp.MustCompile(`\baudit(?:NoteTx|KeyChange)\(\w+, \w+, ` + auditValue),
	}
	auditTypeSites = []*regexp.Regexp{
		regexp.MustCompile(`\b[rR]esourceType:\s*` + auditValue),
		regexp.MustCompile(`\.LogInTxFields\(\w+, \w+, \w+, ` + auditValue),
	}
	// Logger.Log(ctx, tenantID, action, resourceType, ...) names both.
	auditLogCall = regexp.MustCompile(`\.Log\([^"\n]*?, tenantID, ` + auditValue + `, (?:` + auditValue + `|resourceType)`)
	anyAuditLog  = regexp.MustCompile(`\.Log\([^\n]*, tenantID, `)
)

// The Audit log page's two filter menus are fixed lists in
// web-v2/src/lib/auditVocabulary.ts. A value the code writes and a list lacks
// cannot be filtered on, and nothing on the page says so.
func TestAuditFilterLists_HoldEveryValueTheCodeWrites(t *testing.T) {
	consts := domainStringConsts(t)
	actions, types := map[string]string{}, map[string]string{}
	add := func(to map[string]string, value, path string) {
		if name, ok := strings.CutPrefix(value, "domain."); ok {
			value = consts[name]
		}
		if value = strings.Trim(value, `"`); value != "" {
			to[value] = path
		}
	}
	for path, src := range sourceFiles(t) {
		src = stripLineComments(src)
		for _, re := range auditActionSites {
			for _, m := range re.FindAllStringSubmatch(src, -1) {
				add(actions, m[1], path)
			}
		}
		for _, re := range auditTypeSites {
			for _, m := range re.FindAllStringSubmatch(src, -1) {
				add(types, m[1], path)
			}
		}
		calls := auditLogCall.FindAllStringSubmatch(src, -1)
		for _, m := range calls {
			add(actions, m[1], path)
			add(types, m[2], path)
		}
		if n := len(anyAuditLog.FindAllString(src, -1)); n != len(calls) {
			t.Errorf("%s: %d audit Log calls, but the scan reads %d of them", path, n, len(calls))
		}
	}

	src, err := os.ReadFile(filepath.Join(internalDir(t), "..", "web-v2", "src", "lib", "auditVocabulary.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for name, written := range map[string]map[string]string{"AUDIT_ACTIONS": actions, "AUDIT_RESOURCE_TYPES": types} {
		if len(written) < 15 {
			t.Errorf("%s: the scan found only %d values, so it no longer matches how rows are written", name, len(written))
		}
		_, list, found := strings.Cut(string(src), "export const "+name+" = [")
		if !found {
			t.Fatalf("auditVocabulary.ts has no %s", name)
		}
		list, _, _ = strings.Cut(list, "\n]")
		for value, path := range written {
			if !strings.Contains(list, "'"+value+"'") {
				t.Errorf("%s lacks %q, which %s writes", name, value, path)
			}
		}
	}
}
