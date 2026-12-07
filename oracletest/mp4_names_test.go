package oracletest

// The MP4 name table cells. container/mp4's tag tables are a hand mirror of
// the library's (waxlabel.NameTable), so every row of the library's table
// has to read as the same keys through both readers, and every name the
// mirror reads has to be one the library reads as the same key.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	waxlabel "github.com/colespringer/waxlabel"
)

const mp4TagSource = "container/mp4/tagkeys.go"

// mp4NumericAtoms are the atoms container/mp4's decodeItem reads as numbers,
// each with the keys its case names: the switch is the native table of the
// atom store's binary items. It fails, never skips, when the switch moved or
// holds a case it cannot read.
func mp4NumericAtoms(t *testing.T) map[string][]string {
	t.Helper()
	atoms, err := switchCases("../container/mp4/tags.go", "decodeItem")
	if err != nil {
		t.Fatal(err)
	}
	delete(atoms, "----")
	return atoms
}

// switchCases returns the string cases of the switch in the function fn of
// the Go source file at path, each with the string literals its body holds.
// A case expression that is no string literal is an error, since skipping it
// would shrink the sweep without a word.
func switchCases(path, fn string) (map[string][]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return nil, err
	}
	cases := map[string][]string{}
	var bad ast.Expr
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name.Name != fn {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			cc, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, e := range cc.List {
				name, ok := stringLit(e)
				if !ok {
					bad = e
					continue
				}
				lits := []string{}
				ast.Inspect(cc, func(n ast.Node) bool {
					if lit, ok := n.(*ast.BasicLit); ok && lit != e {
						if s, ok := stringLit(lit); ok {
							lits = append(lits, s)
						}
					}
					return true
				})
				cases[name] = lits
			}
			return false
		})
	}
	if bad != nil {
		return nil, fmt.Errorf("%s in %s has a case %s that is no string literal; update the extractor", fn, path, types.ExprString(bad))
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no cases of %s in %s: it moved or changed shape; update the extractor", fn, path)
	}
	return cases, nil
}

// TestTableExtractorsRefuseNonLiterals: a table row or a case the extractors
// cannot read as a string is a failure, never a row skipped.
func TestTableExtractorsRefuseNonLiterals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "src.go")
	src := `package x

const k = "K"

var literal = map[string]string{"a": "A"}
var keyed = map[string]string{"a": "A", k: "B"}
var listed = []string{"a", k}

func decodeItem(atom string) {
	switch atom {
	case "x":
		f("X")
	case k:
	}
}

func f(string) {}
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if rows, err := parseTable(path, "literal"); err != nil || !maps.Equal(rows, map[string]string{"a": "A"}) {
		t.Errorf("a table of literals: %v, %v", rows, err)
	}
	for _, name := range []string{"keyed", "listed"} {
		if rows, err := parseTable(path, name); err == nil {
			t.Errorf("%s: a row named by a constant was skipped: %v", name, rows)
		}
	}
	if cases, err := switchCases(path, "decodeItem"); err == nil {
		t.Errorf("a case named by a constant was skipped: %v", cases)
	}
}

// mp4Number is an integer item of an atom: a track or disc pair of number
// 3 and total 12 where the atom reads two keys, a genre's 16-bit index, else
// the number 1.
func mp4Number(atom string, keys int) []byte {
	switch {
	case keys > 1:
		return mp4Box(atom, mp4Data(0, []byte{0, 0, 0, 3, 0, 12, 0, 0}))
	case atom == "gnre":
		return mp4Box(atom, mp4Data(0, []byte{0, 1}))
	}
	return mp4Box(atom, mp4Data(21, []byte{1}))
}

// TestMP4NameTableAgreesAcrossReaders sweeps every row of the library's MP4
// name table through both readers, in each store as a file spells it: an
// ilst item, a freeform in either case, a keys entry bare and with the
// com.apple.quicktime. prefix, a classic udta text atom. The library has to
// read the row's keys, or the cell compares two empty reads.
func TestMP4NameTableAgreesAcrossReaders(t *testing.T) {
	numeric := mp4NumericAtoms(t)
	qtText := func(atom, text string) []byte {
		return mp4Box(atom, mp4U16(uint16(len(text))), mp4U16(0x55C4), []byte(text))
	}
	for _, r := range waxlabel.NameTable(waxlabel.FamilyMP4) {
		if len(r.Keys) == 0 {
			continue // a picture, read as no key
		}
		v := "v"
		if len(r.Keys) > 1 {
			v = "3/12"
		}
		name := r.Name
		cells := map[string][]byte{}
		switch r.Store {
		case "atom":
			item := mp4Item(name, v)
			if _, ok := numeric[name]; ok {
				item = mp4Number(name, len(r.Keys))
			}
			cells[name] = mp4Movie{udta: [][]byte{mp4Meta(item)}}.build()
		case "freeform":
			for _, spelled := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
				cells[spelled] = mp4Movie{udta: [][]byte{mp4Meta(mp4Freeform("com.apple.iTunes", spelled, v))}}.build()
			}
		case "keys":
			for _, spelled := range []string{name, "com.apple.quicktime." + name} {
				cells[spelled] = mp4Movie{meta: mp4KeysMeta(spelled, v)}.build()
			}
		case "udta":
			cells[name] = mp4Movie{udta: [][]byte{qtText(name, v)}}.build()
		default:
			t.Errorf("a store this sweep does not build: %s %q", r.Store, r.Name)
		}
		for _, spelled := range slices.Sorted(maps.Keys(cells)) {
			native, mapped := mp4Readers(t, cells[spelled])
			if !maps.EqualFunc(native.Tags, mapped.Tags, slices.Equal[[]string]) {
				t.Errorf("%s %q: the container read %q, the tag library %q", r.Store, spelled, native.Tags, mapped.Tags)
			}
			for _, k := range r.Keys {
				if len(mapped.Tags[string(k)]) == 0 {
					t.Errorf("%s %q: the tag library read %q, want %s; the cell is not the row", r.Store, spelled, mapped.Tags, k)
				}
			}
		}
	}
}

// TestMP4NativeNamesAreLibraryNames is the reverse of the sweep: every name
// container/mp4 reads is one the library reads as the same key in the same
// store. The udta reader consults the ilst text table first.
func TestMP4NativeNamesAreLibraryNames(t *testing.T) {
	fam := waxlabel.FamilyMP4
	atom := nameStore{store: "atom"}
	udta := nameStore{store: "udta"}
	freeform := nameStore{store: "freeform", anyCase: true, aliases: true}
	keys := nameStore{store: "keys", aliases: true}

	text := waxflowTable(t, mp4TagSource, "ilstTextKeys")
	checkNativeNames(t, fam, atom, "ilstTextKeys", text)
	numbers := map[string]string{}
	for name, ks := range mp4NumericAtoms(t) {
		if len(ks) == 0 {
			// A case naming no key in its body (gnre's genre lookup): the
			// row has to exist, whatever it reads as.
			if !slices.ContainsFunc(waxlabel.NameTable(fam), func(r waxlabel.NameMapping) bool {
				return r.Store == "atom" && r.Name == name && len(r.Keys) > 0
			}) {
				t.Errorf("decodeItem: atom %q is read natively; no library row in the atom store (native-only)", name)
			}
			continue
		}
		numbers[name] = ks[0]
	}
	checkNativeNames(t, fam, atom, "decodeItem", numbers)
	checkNativeNames(t, fam, udta, "udtaTextKeys", waxflowTable(t, mp4TagSource, "udtaTextKeys"))
	checkNativeNames(t, fam, udta, "ilstTextKeys", text)
	checkNativeNames(t, fam, freeform, "freeformKeys", waxflowTable(t, mp4TagSource, "freeformKeys"))
	checkNativeNames(t, fam, freeform, "atomOnlyKeys", waxflowTable(t, mp4TagSource, "atomOnlyKeys"))
	checkNativeNames(t, fam, keys, "mdtaKeys", waxflowTable(t, mp4TagSource, "mdtaKeys"))
	aliases := waxflowTable(t, mp4TagSource, "keyAliases")
	checkNativeNames(t, fam, freeform, "keyAliases", aliases)
	checkNativeNames(t, fam, keys, "keyAliases", aliases)
}
