package server

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// mcpService is a Home Assistant service as the generated code offers it.
type mcpService struct {
	name    string   // "light.turn_on"
	doc     string   // name and description from Home Assistant
	params  string   // parameter type in package p, e.g. "LightTurnOn"
	fields  []string // "BrightnessPct float64 // ..." lines
	svc     string   // "ent.Svc.Light.TurnOn"
	target  bool     // svc takes a ha.Target first
	methods []string // "light entities: .TurnOn"
}

var (
	paramsDoc = regexp.MustCompile(`^\w+ are the parameters of ([a-z0-9_]+\.[a-z0-9_]+)\.\s*`)
	callsDoc  = regexp.MustCompile(`^\w+ calls ([a-z0-9_]+\.[a-z0-9_]+)( for this entity)?\.`)
	entityDoc = regexp.MustCompile(`^\w+ is an entity of domain ([a-z0-9_]+)\.`)
)

// generatedServices reads the services from the generated sources (ent.go
// and p/p.go), so the tool shows exactly what code can use.
func (s *Server) generatedServices() (map[string]*mcpService, error) {
	fset := token.NewFileSet()
	pFile, err := parser.ParseFile(fset, filepath.Join(s.EntDir, "p", "p.go"), nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("services are not generated yet (is Home Assistant connected?)")
	}
	entFile, err := parser.ParseFile(fset, filepath.Join(s.EntDir, "ent.go"), nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	out := map[string]*mcpService{}

	// Parameter types.
	for _, d := range pFile.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE || len(gd.Specs) != 1 {
			continue
		}
		spec := gd.Specs[0].(*ast.TypeSpec)
		st, ok := spec.Type.(*ast.StructType)
		m := paramsDoc.FindStringSubmatch(gd.Doc.Text())
		if !ok || m == nil {
			continue
		}
		doc := strings.TrimPrefix(gd.Doc.Text(), m[0])
		doc, _, _ = strings.Cut(doc, "Zero values of optional fields")
		sv := &mcpService{name: m[1], params: spec.Name.Name, doc: strings.Join(strings.Fields(doc), " ")}
		for _, f := range st.Fields.List {
			if len(f.Names) != 1 || f.Names[0].Name == "Extra" {
				continue
			}
			sv.fields = append(sv.fields, fmt.Sprintf("%s %s // %s", f.Names[0].Name, types.ExprString(f.Type), strings.Join(strings.Fields(f.Doc.Text()), " ")))
		}
		out[sv.name] = sv
	}

	// Methods: on ent.Svc.<Domain> and on the entities of a domain.
	entityDomain := map[string]string{} // entity type -> domain
	for _, d := range entFile.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.TYPE && len(gd.Specs) == 1 {
			if m := entityDoc.FindStringSubmatch(gd.Doc.Text()); m != nil {
				entityDomain[gd.Specs[0].(*ast.TypeSpec).Name.Name] = m[1]
			}
		}
	}
	for _, d := range entFile.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil {
			continue
		}
		m := callsDoc.FindStringSubmatch(fd.Doc.Text())
		if m == nil || out[m[1]] == nil {
			continue
		}
		sv, recv := out[m[1]], types.ExprString(fd.Recv.List[0].Type)
		if m[2] == "" {
			sv.svc = "ent.Svc." + strings.TrimPrefix(recv, "svc") + "." + fd.Name.Name
			sv.target = len(fd.Type.Params.List) == 2
		} else {
			sv.methods = append(sv.methods, entityDomain[recv]+" entities: <entity>."+fd.Name.Name)
		}
	}
	return out, nil
}

func (s *Server) mcpServices(_ context.Context, a mcpArgs) (string, error) {
	all, err := s.generatedServices()
	if err != nil {
		return "", err
	}
	var found []*mcpService
	if sv := all[strings.ToLower(strings.TrimSpace(a.Query))]; sv != nil {
		found = []*mcpService{sv} // the full name
	} else {
		words := strings.Fields(strings.ToLower(a.Query))
		for _, sv := range all {
			hay := strings.ToLower(sv.name + " " + sv.doc + " " + sv.params + " " + sv.svc)
			match := true
			for _, w := range words {
				match = match && strings.Contains(hay, w)
			}
			if match {
				found = append(found, sv)
			}
		}
		sort.Slice(found, func(i, j int) bool { return found[i].name < found[j].name })
	}
	if len(found) == 0 {
		return "no service matches", nil
	}
	if a.Limit <= 0 {
		a.Limit = 100
	}
	var sb strings.Builder
	if len(found) > mcpServiceDetails {
		for i, sv := range found {
			if i == a.Limit {
				fmt.Fprintf(&sb, "... and %d more\n", len(found)-a.Limit)
				break
			}
			fmt.Fprintf(&sb, "%s\t%s\n", sv.name, sv.doc)
		}
		sb.WriteString("\nFor the Go calls and parameters of a service, search for its full name, e.g. light.turn_on.\n")
		return sb.String(), nil
	}
	for _, sv := range found {
		fmt.Fprintf(&sb, "%s: %s\n", sv.name, sv.doc)
		arg := "p." + sv.params + "{...}"
		for _, m := range sv.methods {
			fmt.Fprintf(&sb, "  method of %s(%s)\n", m, arg)
		}
		if sv.target {
			fmt.Fprintf(&sb, "  on any target: %s(ha.Target{EntityID: []string{\"...\"}}, %s); ha.Target also has DeviceID, AreaID\n", sv.svc, arg)
		} else {
			fmt.Fprintf(&sb, "  call: %s(%s)\n", sv.svc, arg)
		}
		sb.WriteString("  All calls return an error; the parameters may be left out.\n")
		if len(sv.fields) == 0 {
			fmt.Fprintf(&sb, "  p.%s only has Extra map[string]any, for fields sent as-is.\n\n", sv.params)
			continue
		}
		fmt.Fprintf(&sb, "  Fields of p.%s (import \"gohomeassistant.local/ent/p\"):\n", sv.params)
		for _, f := range sv.fields {
			fmt.Fprintf(&sb, "    %s\n", f)
		}
		sb.WriteString("    Extra map[string]any // additional fields, sent as-is\n\n")
	}
	return sb.String(), nil
}

// mcpServiceDetails is how many services are shown with their parameters;
// more matches are listed by name only.
const mcpServiceDetails = 5
