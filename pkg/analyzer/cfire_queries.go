package analyzer

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

func cfireJSONFieldName(fld cfireOutlineField) string {
	if tag := reflect.StructTag(fld.Tag).Get("json"); tag != "" {
		if comma := strings.IndexByte(tag, ','); comma >= 0 {
			tag = tag[:comma]
		}
		if tag != "" && tag != "-" {
			return tag
		}
	}
	return fld.Name
}

var (
	cfireFnHeaderRe    = regexp.MustCompile(`(?m)^[ \t]*(?:pub[ \t]+)?fn[ \t]+([A-Za-z_][A-Za-z0-9_]*)\b`)
	cfireVarInitHeadRe = regexp.MustCompile(`\b(?:mut[ \t]+)?([A-Za-z_][A-Za-z0-9_]*)(?:[ \t]*:[ \t]*[^=\n]+)?[ \t]*:?=[ \t]*(?:try[ \t]+)?([A-Za-z_][A-Za-z0-9_]*)\.query\s*\(\s*\)`)
	cfireBranchStartRe = regexp.MustCompile(`\b(?:if|else\s+if|else|for|while|match)\b`)
)

func extractCfireQueryComposites(filePaths []string, dir string, graph *AppGraph) {
	entityByVar := map[string]int{}
	fieldOrder := map[int]map[string]int{}
	for idx, r := range graph.Resources {
		if r.Kind != "entity" {
			continue
		}
		entityByVar[r.Var] = idx
		if r.Package != "" && !strings.Contains(r.Var, ".") {
			entityByVar[r.Package+"."+r.Var] = idx
		}
		ord := map[string]int{}
		for fi, name := range r.Indexes {
			ord[name] = fi
		}
		fieldOrder[idx] = ord
	}
	if len(entityByVar) == 0 {
		return
	}

	seen := map[int]map[string]bool{}
	takoMarker := string(filepath.Separator) + ".tako" + string(filepath.Separator)

	for _, p := range filePaths {
		if strings.Contains(p, takoMarker) || strings.Contains(p, "/.tako/") || strings.HasSuffix(p, "_test.cf") {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		rel := p
		if dir != "" {
			if r, relErr := filepath.Rel(dir, p); relErr == nil {
				rel = r
			}
		}
		cleaned := stripCfireCommentsKeepLines(string(raw))
		for _, fnBlock := range splitCfireFunctions(cleaned) {
			collectCfireFnQueries(fnBlock, rel, entityByVar, fieldOrder, graph, seen)
		}
	}
}

type cfireFnBlock struct {
	name      string
	startLine int
	body      string
}

func splitCfireFunctions(src string) []cfireFnBlock {
	var blocks []cfireFnBlock
	locs := cfireFnHeaderRe.FindAllStringSubmatchIndex(src, -1)
	for _, m := range locs {
		name := src[m[2]:m[3]]
		openIdx := findFnBodyBrace(src, m[1])
		if openIdx < 0 {
			continue
		}
		closeIdx := findMatchingDelimiter(src, openIdx, '{', '}')
		if closeIdx < 0 {
			continue
		}
		line := 1 + strings.Count(src[:m[0]], "\n")
		blocks = append(blocks, cfireFnBlock{
			name:      name,
			startLine: line,
			body:      src[openIdx+1 : closeIdx],
		})
	}
	return blocks
}

func findFnBodyBrace(src string, from int) int {
	depthParen := 0
	for i := from; i < len(src); i++ {
		switch src[i] {
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '{':
			if depthParen == 0 {
				return i
			}
		case ';':
			if depthParen == 0 {
				return -1
			}
		}
	}
	return -1
}

func findMatchingDelimiter(src string, openIdx int, openCh, closeCh byte) int {
	depth := 0
	inStr := false
	strQuote := byte(0)
	for i := openIdx; i < len(src); i++ {
		c := src[i]
		if inStr {
			if c == '\\' && strQuote == '"' && i+1 < len(src) {
				i++
				continue
			}
			if c == strQuote {
				inStr = false
			}
			continue
		}
		switch c {
		case '"', '`':
			inStr = true
			strQuote = c
		case openCh:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func collectCfireFnQueries(fn cfireFnBlock, relPath string, entityByVar map[string]int, fieldOrder map[int]map[string]int, graph *AppGraph, seen map[int]map[string]bool) {
	lines := strings.Split(fn.body, "\n")
	varEntities := map[string]int{}
	varMods := map[string][]queryMod{}
	depth := 0

	for li, line := range lines {
		absLine := fn.startLine + li
		trimmed := strings.TrimSpace(line)
		isCond := depth > 0 || cfireBranchStartRe.MatchString(trimmed)

		if m := cfireVarInitHeadRe.FindStringSubmatchIndex(line); len(m) == 6 {
			varName := line[m[2]:m[3]]
			entityVar := line[m[4]:m[5]]
			if entIdx, ok := entityByVar[entityVar]; ok && !strings.Contains(trimmed, ".all(") && !strings.Contains(trimmed, ".first(") && !strings.Contains(trimmed, ".count(") {
				mods, _ := parseBalancedChain(line, m[1], isCond)
				varEntities[varName] = entIdx
				varMods[varName] = append(varMods[varName], mods...)
			}
		}

		for varName := range varEntities {
			mods := parseBalancedVarChain(line, varName, depth > 0)
			if len(mods) > 0 {
				varMods[varName] = append(varMods[varName], mods...)
			}
		}

		// Inline Entity.query().where(...).order_by(...) chains
		for entVar, entIdx := range entityByVar {
			needle := entVar + ".query("
			searchFrom := 0
			for searchFrom < len(line) {
				idx := strings.Index(line[searchFrom:], needle)
				if idx < 0 {
					break
				}
				pos := searchFrom + idx
				if pos > 0 && isIdentChar(line[pos-1]) {
					searchFrom = pos + len(needle)
					continue
				}
				openParen := pos + len(entVar) + len(".query")
				closeParen := findMatchingDelimiter(line, openParen, '(', ')')
				if closeParen < 0 {
					break
				}
				mods, nextPos := parseBalancedChain(line, closeParen+1, false)
				searchFrom = nextPos
				// Skip lines tracked as variable initializers.
				if vm := cfireVarInitHeadRe.FindStringSubmatch(line); len(vm) == 6 {
					if _, tracked := varEntities[vm[1]]; tracked && !strings.Contains(trimmed, ".all(") && !strings.Contains(trimmed, ".first(") {
						continue
					}
				}
				for _, shape := range shapesOf(mods) {
					addCfireCompositeShape(entIdx, shape, fmt.Sprintf("%s:%d %s", relPath, absLine, fn.name), fieldOrder[entIdx], graph, seen)
				}
			}
		}

		depth += netBraceDelta(line)
		if depth < 0 {
			depth = 0
		}
	}

	for varName, entIdx := range varEntities {
		mods := varMods[varName]
		if len(mods) == 0 {
			continue
		}
		var optionalCount int
		for _, m := range mods {
			if m.optional {
				optionalCount++
			}
		}
		if optionalCount > maxOptionalMods {
			continue
		}
		srcNote := fmt.Sprintf("%s:%d %s", relPath, fn.startLine, fn.name)
		for _, shape := range shapesOf(mods) {
			addCfireCompositeShape(entIdx, shape, srcNote, fieldOrder[entIdx], graph, seen)
		}
	}
}

func parseBalancedVarChain(line, varName string, guarded bool) []queryMod {
	var allMods []queryMod
	searchFrom := 0
	for searchFrom < len(line) {
		idx := strings.Index(line[searchFrom:], varName)
		if idx < 0 {
			break
		}
		pos := searchFrom + idx
		if (pos > 0 && isIdentChar(line[pos-1])) || (pos+len(varName) < len(line) && isIdentChar(line[pos+len(varName)])) {
			searchFrom = pos + len(varName)
			continue
		}
		after := skipWS(line, pos+len(varName))
		if after >= len(line) || line[after] != '.' {
			searchFrom = after
			continue
		}
		mods, nextPos := parseBalancedChain(line, after, guarded)
		allMods = append(allMods, mods...)
		if nextPos <= pos {
			searchFrom = pos + len(varName)
		} else {
			searchFrom = nextPos
		}
	}
	return allMods
}

func parseBalancedChain(s string, start int, guarded bool) ([]queryMod, int) {
	var mods []queryMod
	i := start
	for i < len(s) {
		i = skipWS(s, i)
		if i >= len(s) || s[i] != '.' {
			break
		}
		i = skipWS(s, i+1)
		nameStart := i
		for i < len(s) && isIdentChar(s[i]) {
			i++
		}
		method := s[nameStart:i]
		i = skipWS(s, i)
		if i >= len(s) || s[i] != '(' {
			break
		}
		closeIdx := findMatchingDelimiter(s, i, '(', ')')
		if closeIdx < 0 {
			break
		}
		argStr := strings.TrimSpace(s[i+1 : closeIdx])
		switch method {
		case "where":
			if field, ok := firstStringLiteral(argStr); ok {
				mods = append(mods, queryMod{field: field, optional: guarded})
			}
		case "order_by":
			if field, ok := firstStringLiteral(argStr); ok {
				dir := "asc"
				if strings.HasPrefix(field, "-") {
					field = field[1:]
					dir = "desc"
				}
				mods = append(mods, queryMod{field: field, dir: dir, optional: guarded})
			}
		case "limit", "offset", "cursor", "filter", "all", "first", "count", "each":
		default:
			return mods, closeIdx + 1
		}
		i = closeIdx + 1
	}
	return mods, i
}

func firstStringLiteral(args string) (string, bool) {
	i := skipWS(args, 0)
	if i >= len(args) || args[i] != '"' {
		return "", false
	}
	j := i + 1
	for j < len(args) {
		if args[j] == '\\' && j+1 < len(args) {
			j += 2
			continue
		}
		if args[j] == '"' {
			val, err := strconv.Unquote(args[i : j+1])
			if err != nil {
				return args[i+1 : j], true
			}
			return val, true
		}
		j++
	}
	return "", false
}

func skipWS(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}

func isIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func addCfireCompositeShape(entIdx int, shape queryChain, source string, order map[string]int, graph *AppGraph, seen map[int]map[string]bool) {
	var filters []string
	for f := range shape.filters {
		filters = append(filters, f)
	}
	sort.Slice(filters, func(i, j int) bool {
		oi, okI := order[filters[i]]
		oj, okJ := order[filters[j]]
		if okI && okJ && oi != oj {
			return oi < oj
		}
		return filters[i] < filters[j]
	})

	tuple := make([]string, 0, len(filters)+len(shape.orders))
	tuple = append(tuple, filters...)
	for _, o := range shape.orders {
		if shape.filters[o.field] {
			continue
		}
		if o.dir == "desc" {
			tuple = append(tuple, "-"+o.field)
		} else {
			tuple = append(tuple, o.field)
		}
	}
	if len(tuple) < 2 {
		return
	}
	key := strings.Join(tuple, ",")
	if seen[entIdx] == nil {
		seen[entIdx] = map[string]bool{}
	}
	if seen[entIdx][key] {
		return
	}
	seen[entIdx][key] = true
	graph.Resources[entIdx].Composites = append(graph.Resources[entIdx].Composites, tuple)
	graph.Resources[entIdx].CompositeSources = append(graph.Resources[entIdx].CompositeSources, source)
}

func netBraceDelta(line string) int {
	delta := 0
	inStr := false
	q := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inStr {
			if c == '\\' && q == '"' && i+1 < len(line) {
				i++
				continue
			}
			if c == q {
				inStr = false
			}
			continue
		}
		switch c {
		case '"', '`':
			inStr = true
			q = c
		case '{':
			delta++
		case '}':
			delta--
		}
	}
	return delta
}

func stripCfireCommentsKeepLines(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	inStr := false
	q := byte(0)
	inLineComment := false
	inBlockComment := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlockComment = false
				i++
				continue
			}
			if c == '\n' {
				b.WriteByte('\n')
			}
			continue
		}
		if inStr {
			b.WriteByte(c)
			if c == '\\' && q == '"' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
				continue
			}
			if c == q {
				inStr = false
			}
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if src[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		if c == '"' || c == '`' {
			inStr = true
			q = c
		}
		b.WriteByte(c)
	}
	return b.String()
}
