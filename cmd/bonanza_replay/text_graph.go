package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"strconv"
	"strings"

	"bonanza.build/pkg/model/evaluation/graphanalysis"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"
)

// textGraphKey is a line of a build graph in text format.
type textGraphKey struct {
	typeName     string
	keyReference uint64
	value        uint64
	dependencies []int
}

// parseHexPrefix interprets the first 16 hexadecimal digits of a
// reference as an integer.
func parseHexPrefix(s string) (uint64, error) {
	if len(s) < 16 {
		return 0, fmt.Errorf("reference %#v is shorter than 16 hexadecimal digits", s)
	}
	return strconv.ParseUint(s[:16], 16, 64)
}

// readTextGraph reads the build graph of a cold build in the text
// format of the translated reference graphs (e.g. envoy.full.txt.gz):
// one line per key, consisting of the key's reference, the name of its
// message, a lookup flag, an override flag, the reference of its value
// and a comma separated list of the references of its dependencies,
// separated by spaces. References are hexadecimal. Files whose name
// ends in ".gz" are decompressed. The flags are not used: whether keys
// are lookups follows from their types, as for recordings, and
// overridden keys have no dependencies.
//
// Translated graphs may contain cycles. The key on which no other key
// depends that has the most dependencies is the root. Dependencies on
// keys that are on the stack of a depth-first search from the root are
// removed, as are keys that are not reachable from it.
func readTextGraph(path string, kt *keyTypes) (*graphanalysis.Outcomes, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	}

	indices := map[string]int{}
	var keys []textGraphKey
	var dependencyNames [][]string
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1<<20), 1<<30)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		fields := strings.Split(scanner.Text(), " ")
		if len(fields) < 5 {
			return nil, fmt.Errorf("line %d: expected at least 5 fields", lineNumber)
		}
		keyReference, err := parseHexPrefix(fields[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNumber, err)
		}
		value, err := parseHexPrefix(fields[4])
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNumber, err)
		}
		if _, ok := indices[fields[0]]; ok {
			return nil, fmt.Errorf("line %d: duplicate key %#v", lineNumber, fields[0])
		}
		indices[fields[0]] = len(keys)
		typeName := strings.TrimSuffix(strings.TrimPrefix(fields[1], "bonanza.model.analysis."), ".Key")
		keys = append(keys, textGraphKey{
			typeName:     strings.ReplaceAll(typeName, "Http", "HTTP"),
			keyReference: keyReference,
			value:        value,
		})
		var names []string
		if len(fields) > 5 && fields[5] != "" {
			names = strings.Split(fields[5], ",")
		}
		dependencyNames = append(dependencyNames, names)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	hasDependents := make([]bool, len(keys))
	for i, names := range dependencyNames {
		for _, name := range names {
			if j, ok := indices[name]; ok {
				keys[i].dependencies = append(keys[i].dependencies, j)
				hasDependents[j] = true
			}
		}
	}
	root := -1
	for i, key := range keys {
		if !hasDependents[i] && (root < 0 || len(key.dependencies) > len(keys[root].dependencies)) {
			root = i
		}
	}
	if root < 0 {
		return nil, fmt.Errorf("graph does not contain any keys on which no other keys depend")
	}

	// Remove back edges with a depth-first search from the root.
	const (
		unvisited = iota
		onStack
		visited
	)
	colors := make([]uint8, len(keys))
	type frame struct{ key, next int }
	stack := []frame{{key: root}}
	colors[root] = onStack
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		key := &keys[top.key]
		if top.next < len(key.dependencies) {
			dependency := key.dependencies[top.next]
			switch colors[dependency] {
			case unvisited:
				colors[dependency] = onStack
				top.next++
				stack = append(stack, frame{key: dependency})
			case onStack:
				key.dependencies = append(key.dependencies[:top.next], key.dependencies[top.next+1:]...)
			default:
				top.next++
			}
		} else {
			colors[top.key] = visited
			stack = stack[:len(stack)-1]
		}
	}

	outcomes := &graphanalysis.Outcomes{
		KeyReferenceTypes: []model_evaluation_pb.KeyReferenceType{
			model_evaluation_pb.KeyReferenceType_KEY,
			model_evaluation_pb.KeyReferenceType_ERASED_KEY,
			model_evaluation_pb.KeyReferenceType_KEY_TYPE,
		},
		Keys: map[graphanalysis.Key]graphanalysis.Outcome{},
	}
	for i, key := range keys {
		if colors[i] != visited {
			continue
		}
		typeReference, ok := kt.byName[key.typeName]
		if !ok {
			h := fnv.New64a()
			h.Write([]byte(key.typeName))
			typeReference = h.Sum64()
		}
		dependencies := make([]graphanalysis.Key, 0, len(key.dependencies))
		for _, dependency := range key.dependencies {
			dependencies = append(dependencies, graphanalysis.Key(dependency+1))
		}
		outcomes.Keys[graphanalysis.Key(i+1)] = graphanalysis.Outcome{
			KeyReferences:  []uint64{key.keyReference, key.keyReference, typeReference},
			ValueReference: key.value,
			Dependencies:   dependencies,
		}
	}
	return outcomes, nil
}
