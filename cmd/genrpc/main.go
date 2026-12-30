// SPDX-License-Identifier: MPL-2.0
// Command genrpc generates frontend/src/rpc.ts, the typed
// TypeScript client for app.DesktopService, from the Go source
// itself: reflection over the DesktopService method set (the
// same set internal/coreserver exposes over loopback RPC) plus
// an AST pass over internal/ for parameter names, doc comments
// and string-enum constants, which reflection cannot see.
//
// Usage (from the repository root):
//
//	make generate-rpc          # rewrite frontend/src/rpc.ts
//	go run ./cmd/genrpc -check # fail if rpc.ts is stale
//
// The output is deterministic: types and methods are sorted,
// so running the generator twice produces no diff. Regenerate
// after changing DesktopService or any type it reaches;
// internal/coreserver's TestMethodSetMatchesGeneratedClient
// guards the method set, and -check guards the rest.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/luckzk/zy-drive/internal/app"
)

const modulePath = "github.com/luckzk/zy-drive"

func main() {
	root := flag.String("root", ".", "repository root")
	out := flag.String("out", "", "output file (default <root>/frontend/src/rpc.ts)")
	check := flag.Bool("check", false, "exit 1 if the output file differs from a fresh generation")
	flag.Parse()

	outPath := *out
	if outPath == "" {
		outPath = filepath.Join(*root, "frontend", "src", "rpc.ts")
	}
	generated, err := generate(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "genrpc:", err)
		os.Exit(1)
	}
	if *check {
		current, err := os.ReadFile(outPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "genrpc:", err)
			os.Exit(1)
		}
		if !bytes.Equal(current, generated) {
			fmt.Fprintf(os.Stderr, "genrpc: %s is stale; run `make generate-rpc`\n", outPath)
			os.Exit(1)
		}
		return
	}
	if err := os.WriteFile(outPath, generated, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "genrpc:", err)
		os.Exit(1)
	}
}

// sourceInfo is everything the AST pass learns that reflection
// cannot: doc comments, parameter names and enum constants.
type sourceInfo struct {
	typeDocs  map[string]string   // pkgPath.Type -> doc
	fieldDocs map[string]string   // pkgPath.Type.Field -> doc
	enums     map[string][]string // pkgPath.Type -> literal values, declaration order
	params    map[string][]string // DesktopService method -> parameter names (ctx included)
}

func scanSource(root string) (*sourceInfo, error) {
	info := &sourceInfo{
		typeDocs:  map[string]string{},
		fieldDocs: map[string]string{},
		enums:     map[string][]string{},
		params:    map[string][]string{},
	}
	var files []string
	base := filepath.Join(root, "internal")
	err := filepath.Walk(base, func(path string, d os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	fset := token.NewFileSet()
	for _, path := range files {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil, err
		}
		pkgPath := modulePath + "/" + filepath.ToSlash(filepath.Dir(rel))
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				scanGenDecl(info, pkgPath, d)
			case *ast.FuncDecl:
				scanFuncDecl(info, d)
			}
		}
	}
	return info, nil
}

func scanGenDecl(info *sourceInfo, pkgPath string, d *ast.GenDecl) {
	switch d.Tok {
	case token.TYPE:
		for _, spec := range d.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			doc := ts.Doc
			if doc == nil && len(d.Specs) == 1 {
				doc = d.Doc
			}
			key := pkgPath + "." + ts.Name.Name
			if doc != nil {
				info.typeDocs[key] = strings.TrimSpace(doc.Text())
			}
			if st, ok := ts.Type.(*ast.StructType); ok {
				for _, field := range st.Fields.List {
					text := ""
					if field.Doc != nil {
						text = strings.TrimSpace(field.Doc.Text())
					} else if field.Comment != nil {
						text = strings.TrimSpace(field.Comment.Text())
					}
					if text == "" {
						continue
					}
					for _, name := range field.Names {
						info.fieldDocs[key+"."+name.Name] = text
					}
				}
			}
		}
	case token.CONST:
		// Track the type across a block: specs after the first
		// may omit it (iota style) and inherit the previous one.
		lastType := ""
		for _, spec := range d.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if vs.Type != nil {
				if id, ok := vs.Type.(*ast.Ident); ok {
					lastType = id.Name
				} else {
					lastType = ""
				}
			}
			if lastType == "" {
				continue
			}
			for _, value := range vs.Values {
				lit, ok := value.(*ast.BasicLit)
				if !ok || (lit.Kind != token.STRING && lit.Kind != token.INT) {
					continue
				}
				key := pkgPath + "." + lastType
				info.enums[key] = append(info.enums[key], lit.Value)
			}
		}
	}
}

func scanFuncDecl(info *sourceInfo, d *ast.FuncDecl) {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return
	}
	recv := d.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	id, ok := recv.(*ast.Ident)
	if !ok || id.Name != "DesktopService" {
		return
	}
	var names []string
	for _, field := range d.Type.Params.List {
		if len(field.Names) == 0 {
			names = append(names, "")
			continue
		}
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	info.params[d.Name.Name] = names
	if d.Doc != nil {
		info.fieldDocs[modulePath+"/internal/app.DesktopService."+d.Name.Name] =
			strings.TrimSpace(d.Doc.Text())
	}
}

// generator accumulates the named types the client needs.
type generator struct {
	info     *sourceInfo
	types    map[string]*namedType // TS name -> definition
	byGoType map[string]string     // pkgPath.Name -> TS name
}

type namedType struct {
	tsName string
	goKey  string
	doc    string
	body   string // rendered definition, filled once fields are walked
}

func generate(root string) ([]byte, error) {
	info, err := scanSource(root)
	if err != nil {
		return nil, err
	}
	g := &generator{
		info:     info,
		types:    map[string]*namedType{},
		byGoType: map[string]string{},
	}

	svc := reflect.TypeOf(&app.DesktopService{})
	type method struct {
		goName string
		render string
	}
	var methods []method
	for i := 0; i < svc.NumMethod(); i++ {
		m := svc.Method(i)
		render, err := g.renderMethod(m)
		if err != nil {
			return nil, fmt.Errorf("method %s: %w", m.Name, err)
		}
		methods = append(methods, method{goName: m.Name, render: render})
	}

	// Events the shell/core push to the page. The payload types
	// live in internal/app so this table is the only place the
	// wire names are declared for the client; the senders are
	// internal/coreserver (app-event pump, shell-event relay)
	// and the Swift shell (exit/menu requests via the core).
	events := []struct {
		key     string
		name    string
		payload reflect.Type
		doc     string
	}{
		{
			key: "zydriveExitRequest", name: "zydrive:exit-request",
			payload: reflect.TypeOf(struct{}{}),
			doc: "zydriveExitRequest asks the main window to show the exit\n" +
				"confirmation dialog; the frontend answers through the\n" +
				"ConfirmExit RPC and reads the running sync/transfer\n" +
				"counts itself via GetExitSummary.",
		},
		{
			key: "zydriveMenuAction", name: "zydrive:menu-action",
			payload: reflect.TypeOf(app.MenuActionPayload{}),
			doc: "zydriveMenuAction routes a menu-bar shortcut to a page;\n" +
				"the frontend switches on payload.action (see\n" +
				"lib/menuAction.ts for the contract).",
		},
		{
			key: "zydriveAppEvent", name: "zydrive:app-event",
			payload: reflect.TypeOf(app.Event{}),
			doc: "zydriveAppEvent forwards the in-process EventBus to the\n" +
				"frontend: one multiplexed event carrying app.Event —\n" +
				"the bus itself is single-channel and Type-discriminated,\n" +
				"so one bridge event preserves that shape. The frontend\n" +
				"dispatches on ev.type (\"browse.refreshed\" /\n" +
				"\"browse.error\" / \"job.done\" / \"job.failed\" / ...).",
		},
	}
	var eventLines []string
	for _, ev := range events {
		payload, err := g.tsType(ev.payload)
		if err != nil {
			return nil, fmt.Errorf("event %s: %w", ev.name, err)
		}
		eventLines = append(eventLines,
			docComment(ev.doc, "  ")+
				fmt.Sprintf("  %s: event<%s>(%q),", ev.key, payload, ev.name))
	}

	var b strings.Builder
	b.WriteString(bridgeHeader)

	// Types, alphabetical by TS name. Bodies are rendered
	// eagerly in registerType; guard against a registration
	// path that forgot to render, fail loudly.
	for _, nt := range g.types {
		if nt.body == "" {
			return nil, fmt.Errorf("genrpc: internal error: unrendered types remain")
		}
	}
	names := make([]string, 0, len(g.types))
	for name := range g.types {
		names = append(names, name)
	}
	sort.Strings(names)
	b.WriteString("// ---- Types ----\n\n")
	for _, name := range names {
		nt := g.types[name]
		if nt.doc != "" {
			b.WriteString(docComment(nt.doc, ""))
		}
		b.WriteString(nt.body)
		b.WriteString("\n\n")
	}

	b.WriteString("// ---- Services ----\n\n")
	b.WriteString("/** DesktopService is the RPC service for the desktop frontend. */\n")
	b.WriteString("export const DesktopService = {\n")
	for _, m := range methods {
		b.WriteString(m.render)
		b.WriteString("\n")
	}
	b.WriteString("} as const;\n\n")

	b.WriteString("// ---- Events ----\n\n")
	b.WriteString("/** Events sent by the Go side. Subscribe with `events.name.on(listener)`. */\n")
	b.WriteString("export const events = {\n")
	b.WriteString(strings.Join(eventLines, "\n"))
	b.WriteString("\n} as const;\n")
	return []byte(b.String()), nil
}

var (
	contextType = reflect.TypeOf((*context.Context)(nil)).Elem()
	errorType   = reflect.TypeOf((*error)(nil)).Elem()
	timeType    = reflect.TypeOf(time.Time{})
)

// tsReserved are words that cannot be parameter names as-is.
var tsReserved = map[string]bool{
	"break": true, "case": true, "catch": true, "class": true,
	"const": true, "continue": true, "debugger": true, "default": true,
	"delete": true, "do": true, "else": true, "export": true,
	"extends": true, "false": true, "finally": true, "for": true,
	"function": true, "if": true, "import": true, "in": true,
	"instanceof": true, "new": true, "null": true, "return": true,
	"super": true, "switch": true, "this": true, "throw": true,
	"true": true, "try": true, "typeof": true, "var": true,
	"void": true, "while": true, "with": true, "yield": true,
	"let": true, "static": true, "enum": true, "await": true,
	"implements": true, "package": true, "protected": true,
	"interface": true, "private": true, "public": true,
	"abstract": true, "boolean": true, "byte": true, "char": true,
	"double": true, "final": true, "float": true, "goto": true,
	"int": true, "long": true, "native": true, "short": true,
	"synchronized": true, "transient": true, "volatile": true,
}

func (g *generator) renderMethod(m reflect.Method) (string, error) {
	mt := m.Type
	names := g.info.params[m.Name]
	var argTypes []string
	var argDecls []string
	var argNames []string
	for i := 1; i < mt.NumIn(); i++ { // 0 is the receiver
		in := mt.In(i)
		if in == contextType {
			continue
		}
		ts, err := g.tsType(in)
		if err != nil {
			return "", err
		}
		name := ""
		if i-1 < len(names) {
			name = names[i-1]
		}
		if name == "" || name == "_" {
			name = fmt.Sprintf("arg%d", len(argNames))
		}
		if tsReserved[name] {
			name += "_"
		}
		argTypes = append(argTypes, ts)
		argDecls = append(argDecls, name+": "+ts)
		argNames = append(argNames, name)
	}
	result := "void"
	switch {
	case mt.NumOut() == 0:
	case mt.NumOut() == 1 && mt.Out(0) == errorType:
	case mt.NumOut() == 1:
		ts, err := g.tsType(mt.Out(0))
		if err != nil {
			return "", err
		}
		result = ts
	case mt.NumOut() == 2 && mt.Out(1) == errorType:
		ts, err := g.tsType(mt.Out(0))
		if err != nil {
			return "", err
		}
		result = ts
	default:
		return "", fmt.Errorf("unsupported signature %s (want at most one value plus error)", mt)
	}
	var b strings.Builder
	if d := g.methodDoc(m.Name); d != "" {
		b.WriteString(docComment(d, "  "))
	}
	fmt.Fprintf(&b, "  %s: bind<[%s], %s>(\"DesktopService.%s\", (%s) => [%s]),",
		lowerFirst(m.Name), strings.Join(argTypes, ", "), result, m.Name,
		strings.Join(argDecls, ", "), strings.Join(argNames, ", "))
	return b.String(), nil
}

// methodDoc returns the doc comment of a DesktopService method
// from internal/app/bind.go, collected by the AST pass into
// fieldDocs-style keys under a synthetic type name.
func (g *generator) methodDoc(name string) string {
	return g.info.fieldDocs[modulePath+"/internal/app.DesktopService."+name]
}

// tsType maps a Go type to its TypeScript spelling, registering
// named types for the Types section as it goes.
func (g *generator) tsType(t reflect.Type) (string, error) {
	if t == timeType {
		return "string", nil
	}
	if t.Name() != "" && t.PkgPath() != "" {
		return g.registerNamed(t)
	}
	switch t.Kind() {
	case reflect.Pointer:
		inner, err := g.tsType(t.Elem())
		if err != nil {
			return "", err
		}
		return inner + " | null", nil
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "string", nil // []byte travels as base64 in JSON
		}
		inner, err := g.tsType(t.Elem())
		if err != nil {
			return "", err
		}
		if strings.Contains(inner, " | ") {
			inner = "(" + inner + ")"
		}
		return inner + "[]", nil
	case reflect.Map:
		key, err := g.tsType(t.Key())
		if err != nil {
			return "", err
		}
		value, err := g.tsType(t.Elem())
		if err != nil {
			return "", err
		}
		return "Record<" + key + ", " + value + ">", nil
	case reflect.Struct:
		return g.anonymousStruct(t)
	case reflect.Interface:
		return "unknown", nil
	default:
		return basicTS(t.Kind())
	}
}

func basicTS(kind reflect.Kind) (string, error) {
	switch kind {
	case reflect.String:
		return "string", nil
	case reflect.Bool:
		return "boolean", nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number", nil
	default:
		return "", fmt.Errorf("unsupported Go kind %s", kind)
	}
}

// registerNamed records a named type for the Types section and
// returns its TS name. The body is rendered eagerly; recursion
// through struct fields terminates because the placeholder is
// installed before the fields are walked.
func (g *generator) registerNamed(t reflect.Type) (string, error) {
	goKey := t.PkgPath() + "." + t.Name()
	if tsName, ok := g.byGoType[goKey]; ok {
		return tsName, nil
	}
	tsName := upperFirst(t.Name())
	if existing, ok := g.types[tsName]; ok && existing.goKey != goKey {
		return "", fmt.Errorf("TypeScript name %s claimed by both %s and %s", tsName, existing.goKey, goKey)
	}
	nt := &namedType{tsName: tsName, goKey: goKey, doc: g.info.typeDocs[goKey]}
	g.types[tsName] = nt
	g.byGoType[goKey] = tsName

	var body string
	var err error
	switch {
	case t.Kind() == reflect.Struct:
		fields, ferr := g.structFields(t, goKey, "  ")
		if ferr != nil {
			return "", ferr
		}
		body = "export interface " + tsName + " {\n" + fields + "}"
	case len(g.info.enums[goKey]) > 0:
		body = "export type " + tsName + " = " + strings.Join(g.info.enums[goKey], " | ") + ";"
	default:
		// Named slice/map/basic without constants: alias the
		// underlying shape. Build it from an unnamed twin so
		// tsType does not recurse into this same named type.
		under, uerr := g.underlyingTS(t)
		if uerr != nil {
			return "", uerr
		}
		body = "export type " + tsName + " = " + under + ";"
	}
	nt.body = body
	return tsName, err
}

// underlyingTS spells the underlying type of a named non-struct
// type without naming the type itself.
func (g *generator) underlyingTS(t reflect.Type) (string, error) {
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map, reflect.Pointer, reflect.Interface:
		// reflect cannot fabricate an unnamed twin; walk the
		// shape manually with the same rules as tsType.
		switch t.Kind() {
		case reflect.Slice, reflect.Array:
			if t.Elem().Kind() == reflect.Uint8 {
				return "string", nil
			}
			inner, err := g.tsType(t.Elem())
			if err != nil {
				return "", err
			}
			if strings.Contains(inner, " | ") {
				inner = "(" + inner + ")"
			}
			return inner + "[]", nil
		case reflect.Map:
			key, err := g.tsType(t.Key())
			if err != nil {
				return "", err
			}
			value, err := g.tsType(t.Elem())
			if err != nil {
				return "", err
			}
			return "Record<" + key + ", " + value + ">", nil
		case reflect.Pointer:
			inner, err := g.tsType(t.Elem())
			if err != nil {
				return "", err
			}
			return inner + " | null", nil
		default:
			return "unknown", nil
		}
	default:
		return basicTS(t.Kind())
	}
}

func (g *generator) anonymousStruct(t reflect.Type) (string, error) {
	if t.NumField() == 0 {
		return "{}", nil
	}
	fields, err := g.structFields(t, "", "  ")
	if err != nil {
		return "", err
	}
	return "{\n" + fields + "}", nil
}

// structFields renders the JSON-visible fields of a struct type,
// honouring json tags (name, omitempty, "-") and flattening
// embedded structs the way encoding/json does.
func (g *generator) structFields(t reflect.Type, goKey, indent string) (string, error) {
	var b strings.Builder
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.PkgPath != "" && !field.Anonymous {
			continue // unexported
		}
		tag := field.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		omitempty := false
		for _, opt := range strings.Split(opts, ",") {
			if opt == "omitempty" || opt == "omitzero" {
				omitempty = true
			}
		}
		if field.Anonymous && name == "" {
			embedded := field.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct && embedded != timeType {
				embeddedKey := ""
				if embedded.PkgPath() != "" {
					embeddedKey = embedded.PkgPath() + "." + embedded.Name()
				}
				inner, err := g.structFields(embedded, embeddedKey, indent)
				if err != nil {
					return "", err
				}
				b.WriteString(inner)
				continue
			}
		}
		if field.PkgPath != "" {
			continue // embedded unexported non-struct: not JSON-visible
		}
		if name == "" {
			name = field.Name
		}
		ts, err := g.tsType(field.Type)
		if err != nil {
			return "", fmt.Errorf("field %s.%s: %w", t.Name(), field.Name, err)
		}
		// An omitempty pointer is absent, not null, on the wire;
		// the optional marker already says so.
		if omitempty {
			ts = strings.TrimSuffix(ts, " | null")
		}
		if goKey != "" {
			if doc := g.info.fieldDocs[goKey+"."+field.Name]; doc != "" {
				b.WriteString(docComment(doc, indent))
			}
		}
		optional := ""
		if omitempty {
			optional = "?"
		}
		fmt.Fprintf(&b, "%s%s%s: %s;\n", indent, name, optional, ts)
	}
	return b.String(), nil
}

func docComment(text, indent string) string {
	text = strings.ReplaceAll(text, "*/", "* /")
	lines := strings.Split(text, "\n")
	if len(lines) == 1 {
		return indent + "/** " + lines[0] + " */\n"
	}
	var b strings.Builder
	b.WriteString(indent + "/**\n")
	for _, line := range lines {
		if line == "" {
			b.WriteString(indent + " *\n")
		} else {
			b.WriteString(indent + " * " + line + "\n")
		}
	}
	b.WriteString(indent + " */\n")
	return b.String()
}

func lowerFirst(s string) string {
	r := []rune(s)
	if len(r) > 0 {
		r[0] = unicode.ToLower(r[0])
	}
	return string(r)
}

func upperFirst(s string) string {
	r := []rune(s)
	if len(r) > 0 {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

// bridgeHeader is the hand-written half of rpc.ts: the desktop
// shell bridge the generated client rides on. The Swift shell
// injects globalThis.zyBridge (origin-gated, token inside the
// closure) with call/callWith/on/once; this layer only adapts
// that shape to typed bind/event helpers, so the frontend call
// sites never touch the injected object directly.
const bridgeHeader = `// Code generated by ` + "`make generate-rpc`" + ` (cmd/genrpc). DO NOT EDIT.
//
// Typed RPC client for the Go core (app.DesktopService), plus
// the desktop shell bridge it rides on. Regenerate after
// changing DesktopService or any type it reaches:
//   make generate-rpc

// ---- Shell bridge ----

/** Options of one RPC call; signal cancels it, as fetch does. */
export interface CallOptions {
  signal?: AbortSignal;
}

interface ShellBridge {
  call(method: string, ...args: unknown[]): Promise<unknown>;
  callWith(method: string, args: unknown[], options?: CallOptions): Promise<unknown>;
  on(name: string, listener: (payload: never) => void): () => void;
  once(name: string, listener: (payload: never) => void): () => void;
}

function shellBridge(): ShellBridge {
  const bridge = (globalThis as { zyBridge?: ShellBridge }).zyBridge;
  if (!bridge) {
    throw new Error('桌面壳桥未注入：请在 ZyDrive 桌面窗口中打开。');
  }
  return bridge;
}

/** Reports whether the page runs inside the desktop shell. */
export function isDesktopShell(): boolean {
  return (globalThis as { zyBridge?: ShellBridge }).zyBridge !== undefined;
}

function callWith<T>(method: string, args: unknown[], options?: CallOptions): Promise<T> {
  try {
    return shellBridge().callWith(method, args, options) as Promise<T>;
  } catch (err) {
    return Promise.reject(err);
  }
}

/** A bound RPC method, which a call may cancel via .with({signal}). */
export interface Cancellable<A extends unknown[], R> {
  (...args: A): Promise<R>;
  with(options: CallOptions): (...args: A) => Promise<R>;
}

/**
 * Binds one DesktopService method by name for the generated
 * client below. Arguments are built at call time so the call
 * options can ride along.
 */
export function bind<A extends unknown[], R>(
  method: string,
  args: (...a: A) => unknown[],
): Cancellable<A, R> {
  const bound = ((...a: A) => callWith<R>(method, args(...a))) as Cancellable<A, R>;
  bound.with = (options: CallOptions) => (...a: A) => callWith<R>(method, args(...a), options);
  return bound;
}

/** A typed event sent by the Go side / shell. */
export interface ShellEvent<T> {
  readonly name: string;
  /** Subscribes and returns a function that unsubscribes. */
  on(listener: (payload: T) => void): () => void;
  /** Like on, but unsubscribes after the first event. */
  once(listener: (payload: T) => void): () => void;
}

/** Returns the typed event ` + "`name`" + `; the generated client declares them. */
export function event<T>(name: string): ShellEvent<T> {
  return {
    name,
    on: (listener) => shellBridge().on(name, listener as (payload: never) => void),
    once: (listener) => {
      const off = shellBridge().on(name, ((payload: T) => {
        off();
        listener(payload);
      }) as (payload: never) => void);
      return off;
    },
  };
}

/** Files dropped on the window, e.g. from Finder. */
export interface FileDrop {
  /** Absolute paths of the dropped files and directories. */
  paths: string[];
  /** Where they were dropped, in CSS pixels, like clientX. */
  x: number;
  /** Where they were dropped, in CSS pixels, like clientY. */
  y: number;
}

/**
 * Subscribes to files dropped on the window, with their paths,
 * which DOM drop events do not tell. Returns a function that
 * unsubscribes.
 */
export function onFileDrop(listener: (drop: FileDrop) => void): () => void {
  return event<FileDrop>('zydrive:file-drop').on(listener);
}

`
