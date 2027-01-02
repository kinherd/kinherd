// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Fields of the hub's frames this node leaves out on purpose.
var hubOnly = map[string]string{
	"Hello":       "direct", // no direct connections on this node
	"Heartbeat":   "direct",
	"Welcome":     "tickets ticketKeys routesOnServing",
	"Run":         "path",
	"Protections": "screenOff maxThermal",
	"BenchResult": "accuracy tweaks",
	"Device":      "sdkInt",
}

// Fields this node sends and the hub does not read.
var nodeOnly = map[string]string{
	"BenchResult": "samples", // an optional extra (docs/NODE_PROTOCOL.md)
}

// TestFrameNames compares the JSON names of this node's frames, and the frame types, features and close codes, with
// the hub's. A name only one side knows is an error unless it is listed above; so is an entry above that is not true.
func TestFrameNames(t *testing.T) {
	hub, hubConst := frames(t, filepath.Join("..", "..", "..", "server", "internal", "protocol", "protocol.go"))
	_, sealed := frames(t, filepath.Join("..", "..", "..", "server", "internal", "server", "sealed.go"))
	hubConst["FeatureSealedChat"] = sealed["featureSealedChat"] // the hub has it where it lists the job keys
	node, nodeConst := frames(t, "protocol.go")
	delete(node, "otherOwnerKey") // a context key, not a frame
	lan, _ := frames(t, "lan.go")
	facts, _ := frames(t, filepath.Join("..", "probe", "probe.go"))
	_, trust := frames(t, "trust.go")
	node["LANEndpoint"], node["Device"], nodeConst["TypeTrust"] = lan["Endpoint"], facts["Facts"], trust["TypeTrust"]
	for name, fields := range node {
		want, ok := hub[name]
		if !ok {
			t.Errorf("%s: the hub has no frame of this name", name)
			continue
		}
		for _, f := range strings.Fields(nodeOnly[name]) {
			want = append(want, f)
		}
		for _, f := range strings.Fields(hubOnly[name]) {
			fields = append(fields, f)
		}
		slices.Sort(fields)
		slices.Sort(want)
		if !slices.Equal(fields, want) {
			t.Errorf("%s: this node %v, the hub %v (the listed exceptions included)", name, fields, want)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(nodeConst)) {
		if nodeConst[name] != hubConst[name] && name != "CloseRevoked" { // the hub has it in internal/nodes
			t.Errorf("%s: this node %s, the hub %q", name, nodeConst[name], hubConst[name])
		}
	}
}

// frames reads the JSON names of every struct, and the value of every constant, of one Go file.
func frames(t *testing.T, path string) (map[string][]string, map[string]string) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	structs, consts := map[string][]string{}, map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.TypeSpec:
			if st, ok := x.Type.(*ast.StructType); ok {
				names := []string{}
				for _, field := range st.Fields.List {
					if field.Tag != nil {
						tag, _, _ := strings.Cut(reflect.StructTag(strings.Trim(field.Tag.Value, "`")).Get("json"), ",")
						names = append(names, tag)
					}
				}
				structs[x.Name.Name] = names
			}
		case *ast.ValueSpec:
			if len(x.Values) == 1 {
				if l, ok := x.Values[0].(*ast.BasicLit); ok {
					consts[x.Names[0].Name] = l.Value
				}
			}
		}
		return true
	})
	return structs, consts
}
