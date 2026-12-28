// protoc-gen-blooder: Blood code generation for blooder-style
// services.
//
// For each input .proto it emits:
//
//	<file>.blooder.blood  message structs + hand-rolled proto3
//	                     marshal/unmarshal (via blooder.pb wire helpers),
//	                     per-service handler services, path dispatchers,
//	                     reverse-service callers and Push helpers
//	<file>.hot.blood     packed-struct hot-path functions for methods
//	                     marked `option (blooder.hot) = true;` whose
//	                     messages are fixed-layout scalars
//
// Plugin parameters:
//
//	blood_package=<name>  Blood package name of the app (the
//	                      generated namespace is
//	                      <blood_package>.<proto package>)
//
// Generated Blood goes in the directory matching that namespace
// suffix (e.g. blood_package=blooderapp, proto package pb ->
// blooderapp/pb/*.blooder.blood). Client-streaming methods and
// groups are rejected or skipped (see generateFile); map fields
// become Map<K, V> (marshaled in sorted key order, matching the Go
// generator) and oneofs become a payload enum field named after the
// oneof with a None variant (proto3 optional / synthetic oneofs are
// rejected); everything else from the blooder template protos is
// supported.
package main

import (
	"fmt"
	"sort"
	"strings"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/nosuta/blooder/cmd/protoc-gen-blooder/internal/hotlayout"
)

func main() {
	var flags flagSet
	opts := protogen.Options{ParamFunc: flags.Set}
	opts.Run(func(gen *protogen.Plugin) error {
		for _, f := range gen.Files {
			if !f.Generate {
				continue
			}
			if err := generateFile(gen, f, flags.bloodPackage); err != nil {
				return err
			}
		}
		return nil
	})
}

type flagSet struct{ bloodPackage string }

func (f *flagSet) Set(name, value string) error {
	switch name {
	case "blood_package":
		f.bloodPackage = value
	}
	return nil
}

// ---- naming helpers -----------------------------------------------------

var bloodKeywords = map[string]bool{
	"type": true, "move": true, "mut": true, "let": true, "fn": true,
	"match": true, "loop": true, "if": true, "else": true, "while": true,
	"for": true, "return": true, "break": true, "continue": true,
	"fail": true, "needs": true, "fails": true, "provide": true,
	"test": true, "pub": true, "struct": true, "enum": true,
	"service": true, "layer": true, "const": true, "var": true,
	"in": true, "from": true, "catch": true, "scope": true,
	"fork": true, "defer": true, "errdefer": true, "try": true,
}

func fieldName(protoName string) string {
	name := protoName
	if bloodKeywords[name] {
		name += "_"
	}
	return name
}

// methodName is the Blood handler-method name for an RPC method:
// snake_case, keyword-escaped like field names (Move -> move_).
func methodName(m *protogen.Method) string {
	return fieldName(snake(string(m.Desc.Name())))
}

// snake converts CamelCase to snake_case (ServerStream -> server_stream,
// EchoService -> echo_service, Add -> add).
func snake(s string) string {
	s = strings.ReplaceAll(s, "_", "")
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// flattenName joins nested message/type path segments: pkg.Outer.Inner
// in package pkg -> "OuterInner".
func flattenName(m protoreflect.MessageDescriptor) string {
	var parts []string
	for cur := protoreflect.Descriptor(m); ; {
		if md, ok := cur.(protoreflect.MessageDescriptor); ok {
			parts = append([]string{string(md.Name())}, parts...)
			cur = md.Parent()
			continue
		}
		break
	}
	return strings.Join(parts, "")
}

// bloodTypeName is the Blood-qualified type name for a message. The
// generator context (file package + blood package) decides between a
// bare name (same namespace) and a qualified one.
type genCtx struct {
	bloodPackage string
	protoPackage string // of the file being generated
}

func (c *genCtx) typeName(m protoreflect.MessageDescriptor) string {
	flat := flattenName(m)
	pkg := string(m.ParentFile().Package())
	if pkg == c.protoPackage {
		return flat
	}
	if pkg == "" {
		return c.bloodPackage + "." + flat
	}
	return c.bloodPackage + "." + pkg + "." + flat
}

func (c *genCtx) namespace() string {
	if c.protoPackage == "" {
		return c.bloodPackage
	}
	return c.bloodPackage + "." + c.protoPackage
}

// ---- field typing -------------------------------------------------------

func baseBloodType(c *genCtx, f *protogen.Field) string {
	switch f.Desc.Kind() {
	case protoreflect.BoolKind:
		return "bool"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind, protoreflect.EnumKind:
		return "i32"
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "u32"
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return "i64"
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "u64"
	case protoreflect.FloatKind:
		return "f32"
	case protoreflect.DoubleKind:
		return "f64"
	case protoreflect.StringKind:
		return "str"
	case protoreflect.BytesKind:
		return "Vec<u8>"
	case protoreflect.MessageKind:
		return c.typeName(f.Message.Desc)
	}
	return "i32"
}

func fieldBloodType(c *genCtx, f *protogen.Field) string {
	if f.Desc.IsMap() {
		keyF, valF := mapEntryFields(f)
		return "Map<" + baseBloodType(c, keyF) + ", " + baseBloodType(c, valF) + ">"
	}
	t := baseBloodType(c, f)
	if f.Desc.IsList() {
		return "Vec<" + t + ">"
	}
	return t
}

// mapEntryFields returns the (key, value) fields of a map field's
// synthetic entry message.
func mapEntryFields(f *protogen.Field) (*protogen.Field, *protogen.Field) {
	return f.Message.Fields[0], f.Message.Fields[1]
}

func defaultValue(c *genCtx, f *protogen.Field) string {
	if f.Desc.IsMap() {
		return "Map.new()"
	}
	if f.Desc.IsList() {
		return "[]"
	}
	switch f.Desc.Kind() {
	case protoreflect.BoolKind:
		return "false"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind, protoreflect.EnumKind:
		return "0i32"
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "0u32"
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return "0i64"
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "0u64"
	case protoreflect.FloatKind:
		return "0.0f32"
	case protoreflect.DoubleKind:
		return "0.0f64"
	case protoreflect.StringKind:
		return `""`
	case protoreflect.BytesKind:
		return "[]"
	case protoreflect.MessageKind:
		return c.typeName(f.Message.Desc) + ".new()"
	}
	return "0i32"
}

func wireType(f *protogen.Field) int {
	switch f.Desc.Kind() {
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return 5
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return 1
	case protoreflect.StringKind, protoreflect.BytesKind, protoreflect.MessageKind:
		return 2
	}
	return 0
}

// isPackedKind reports whether repeated fields of this kind use the
// packed (length-delimited) encoding in proto3.
func isPackedKind(f *protogen.Field) bool {
	switch f.Desc.Kind() {
	case protoreflect.StringKind, protoreflect.BytesKind, protoreflect.MessageKind:
		return false
	}
	return true
}

// marshalValueExpr emits the blooder.pb call writing one scalar value
// (no tag) into `out` (already tag-prefixed where needed) for varint
// and fixed kinds, or appends to `out` for packed repeated encoding.
func appendScalar(c *genCtx, f *protogen.Field, valExpr string) string {
	switch f.Desc.Kind() {
	case protoreflect.BoolKind:
		return fmt.Sprintf("blooder.pb.put_varint(mut %s, if %s { 1u64 } else { 0u64 })", "out", valExpr)
	case protoreflect.Int32Kind, protoreflect.EnumKind:
		return fmt.Sprintf("blooder.pb.put_varint(mut out, %s.to_i64().to_u64())", valExpr)
	case protoreflect.Uint32Kind:
		return fmt.Sprintf("blooder.pb.put_varint(mut out, %s.to_u64())", valExpr)
	case protoreflect.Int64Kind:
		return fmt.Sprintf("blooder.pb.put_varint(mut out, %s.to_u64())", valExpr)
	case protoreflect.Uint64Kind:
		return fmt.Sprintf("blooder.pb.put_varint(mut out, %s)", valExpr)
	case protoreflect.Sint32Kind:
		return fmt.Sprintf("blooder.pb.put_varint(mut out, blooder.pb.zigzag32(%s))", valExpr)
	case protoreflect.Sint64Kind:
		return fmt.Sprintf("blooder.pb.put_varint(mut out, blooder.pb.zigzag64(%s))", valExpr)
	case protoreflect.Fixed32Kind:
		return fmt.Sprintf("blooder.pb.append_fixed32(mut out, %s)", valExpr)
	case protoreflect.Sfixed32Kind:
		return fmt.Sprintf("blooder.pb.append_fixed32(mut out, blooder.pb.sfixed32_bits(%s))", valExpr)
	case protoreflect.FloatKind:
		return fmt.Sprintf("blooder.pb.append_fixed32(mut out, blooder.pb.f32_to_bits(%s))", valExpr)
	case protoreflect.Fixed64Kind:
		return fmt.Sprintf("blooder.pb.append_fixed64(mut out, %s)", valExpr)
	case protoreflect.Sfixed64Kind:
		return fmt.Sprintf("blooder.pb.append_fixed64(mut out, blooder.pb.sfixed64_bits(%s))", valExpr)
	case protoreflect.DoubleKind:
		return fmt.Sprintf("blooder.pb.append_fixed64(mut out, blooder.pb.f64_to_bits(%s))", valExpr)
	}
	return ""
}

// singularPutCall writes a tagged singular field assuming the proto3
// default guard has already been emitted by the caller where needed.
func singularMarshalLine(c *genCtx, f *protogen.Field, valExpr string) string {
	n := int(f.Desc.Number())
	switch f.Desc.Kind() {
	case protoreflect.BoolKind:
		return fmt.Sprintf("blooder.pb.put_bool(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Int32Kind, protoreflect.EnumKind:
		return fmt.Sprintf("blooder.pb.put_i32(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Uint32Kind:
		return fmt.Sprintf("blooder.pb.put_u32(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Int64Kind:
		return fmt.Sprintf("blooder.pb.put_i64(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Uint64Kind:
		return fmt.Sprintf("blooder.pb.put_u64(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Sint32Kind:
		return fmt.Sprintf("blooder.pb.put_sint32(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Sint64Kind:
		return fmt.Sprintf("blooder.pb.put_sint64(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Fixed32Kind:
		return fmt.Sprintf("blooder.pb.put_fixed32(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Sfixed32Kind:
		return fmt.Sprintf("blooder.pb.put_sfixed32(mut out, %du64, %s)", n, valExpr)
	case protoreflect.FloatKind:
		return fmt.Sprintf("blooder.pb.put_f32(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Fixed64Kind:
		return fmt.Sprintf("blooder.pb.put_fixed64(mut out, %du64, %s)", n, valExpr)
	case protoreflect.Sfixed64Kind:
		return fmt.Sprintf("blooder.pb.put_sfixed64(mut out, %du64, %s)", n, valExpr)
	case protoreflect.DoubleKind:
		return fmt.Sprintf("blooder.pb.put_f64(mut out, %du64, %s)", n, valExpr)
	case protoreflect.StringKind:
		return fmt.Sprintf("blooder.pb.put_str(mut out, %du64, %s)", n, valExpr)
	case protoreflect.BytesKind:
		return fmt.Sprintf("blooder.pb.put_bytes(mut out, %du64, %s.view_of())", n, valExpr)
	case protoreflect.MessageKind:
		return fmt.Sprintf("blooder.pb.put_len_msg(mut out, %du64, %s.marshal())", n, valExpr)
	}
	return ""
}

// zeroGuard returns the proto3-default omission condition for a
// singular field value expression, or "" for message fields (always
// emitted: Blood message values have no nil).
func zeroGuard(f *protogen.Field, valExpr string) string {
	switch f.Desc.Kind() {
	case protoreflect.BoolKind:
		return valExpr
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind, protoreflect.EnumKind:
		return fmt.Sprintf("%s != 0i32", valExpr)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return fmt.Sprintf("%s != 0u32", valExpr)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return fmt.Sprintf("%s != 0i64", valExpr)
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return fmt.Sprintf("%s != 0u64", valExpr)
	case protoreflect.FloatKind:
		return fmt.Sprintf("%s != 0.0f32", valExpr)
	case protoreflect.DoubleKind:
		return fmt.Sprintf("%s != 0.0f64", valExpr)
	case protoreflect.StringKind, protoreflect.BytesKind:
		return fmt.Sprintf("%s.len() > 0u64", valExpr)
	}
	return ""
}

// readScalarExpr reads one scalar value from data at mut pos.
func readScalarExpr(f *protogen.Field, dataExpr string) string {
	switch f.Desc.Kind() {
	case protoreflect.BoolKind:
		return fmt.Sprintf("blooder.pb.read_varint(%s, mut pos)? != 0u64", dataExpr)
	case protoreflect.Int32Kind, protoreflect.EnumKind:
		return fmt.Sprintf("blooder.pb.read_varint(%s, mut pos)?.to_i64().to_i32()", dataExpr)
	case protoreflect.Uint32Kind:
		return fmt.Sprintf("blooder.pb.read_varint(%s, mut pos)?.to_u32()", dataExpr)
	case protoreflect.Int64Kind:
		return fmt.Sprintf("blooder.pb.read_varint(%s, mut pos)?.to_i64()", dataExpr)
	case protoreflect.Uint64Kind:
		return fmt.Sprintf("blooder.pb.read_varint(%s, mut pos)?", dataExpr)
	case protoreflect.Sint32Kind:
		return fmt.Sprintf("blooder.pb.read_sint32(%s, mut pos)?", dataExpr)
	case protoreflect.Sint64Kind:
		return fmt.Sprintf("blooder.pb.read_sint64(%s, mut pos)?", dataExpr)
	case protoreflect.Fixed32Kind:
		return fmt.Sprintf("blooder.pb.read_fixed32(%s, mut pos)?", dataExpr)
	case protoreflect.Sfixed32Kind:
		return fmt.Sprintf("blooder.pb.read_sfixed32(%s, mut pos)?", dataExpr)
	case protoreflect.FloatKind:
		return fmt.Sprintf("blooder.pb.f32_from_bits(blooder.pb.read_fixed32(%s, mut pos)?)?", dataExpr)
	case protoreflect.Fixed64Kind:
		return fmt.Sprintf("blooder.pb.read_fixed64(%s, mut pos)?", dataExpr)
	case protoreflect.Sfixed64Kind:
		return fmt.Sprintf("blooder.pb.read_sfixed64(%s, mut pos)?", dataExpr)
	case protoreflect.DoubleKind:
		return fmt.Sprintf("blooder.pb.f64_from_bits(blooder.pb.read_fixed64(%s, mut pos)?)?", dataExpr)
	case protoreflect.StringKind:
		return fmt.Sprintf("std.text.from_utf8(blooder.pb.read_len_bytes(%s, mut pos)?)?", dataExpr)
	case protoreflect.BytesKind:
		return fmt.Sprintf("blooder.pb.read_len_bytes(%s, mut pos)?", dataExpr)
	}
	return "0i32"
}

// ---- file generation ----------------------------------------------------

func generateFile(gen *protogen.Plugin, file *protogen.File, bloodPackage string) error {
	if bloodPackage == "" {
		bloodPackage = "app"
	}
	ctx := &genCtx{bloodPackage: bloodPackage, protoPackage: string(file.Desc.Package())}
	if err := validateFile(file); err != nil {
		return err
	}

	var normalServices, reverseServices []*protogen.Service
	for _, svc := range file.Services {
		if strings.HasSuffix(string(svc.Desc.Name()), "ReverseService") {
			reverseServices = append(reverseServices, svc)
		} else {
			normalServices = append(normalServices, svc)
		}
	}
	pushMessages := collectPushMessages(file)

	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by protoc-gen-blooder. DO NOT EDIT.\n// source: %s\n\n", file.Desc.Path())
	fmt.Fprintf(&b, "namespace %s\n\n", ctx.namespace())

	for _, msg := range file.Messages {
		emitMessage(&b, ctx, msg)
	}
	for _, svc := range normalServices {
		emitHandlerService(&b, ctx, svc)
		emitDispatcher(&b, ctx, svc)
	}
	for _, svc := range reverseServices {
		emitReverseCallers(&b, ctx, svc)
	}
	for _, msg := range pushMessages {
		emitPushHelper(&b, ctx, msg, file)
	}

	// Flat output names in the --blooder_out directory (the
	// caller places them in the directory matching the namespace).
	name := fileBase(file.GeneratedFilenamePrefix) + ".blooder.blood"
	g := gen.NewGeneratedFile(name, "")
	g.P(strings.TrimRight(b.String(), "\n"))

	hot := collectHotMethods(normalServices)
	if len(hot) > 0 {
		hotContent := renderHotFile(ctx, hot)
		hg := gen.NewGeneratedFile(fileBase(file.GeneratedFilenamePrefix)+".hot.blood", "")
		hg.P(strings.TrimRight(hotContent, "\n"))
	}
	return nil
}

func fileBase(prefix string) string {
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		return prefix[i+1:]
	}
	return prefix
}

func validateFile(file *protogen.File) error {
	for _, msg := range file.Messages {
		for _, f := range msg.Fields {
			if f.Desc.Kind() == protoreflect.GroupKind {
				return fmt.Errorf("protoc-gen-blooder: group field %s.%s is not supported", msg.Desc.FullName(), f.Desc.Name())
			}
			if oo := f.Desc.ContainingOneof(); oo != nil && strings.HasPrefix(string(oo.Name()), "_") {
				// Synthetic oneofs back proto3 `optional` fields;
				// presence tracking for those is not generated.
				return fmt.Errorf("protoc-gen-blooder: proto3 optional field %s.%s is not supported", msg.Desc.FullName(), f.Desc.Name())
			}
			if f.Desc.IsMap() {
				keyF, valF := mapEntryFields(f)
				switch keyF.Desc.Kind() {
				case protoreflect.BoolKind, protoreflect.Int32Kind, protoreflect.Int64Kind,
					protoreflect.Uint32Kind, protoreflect.Uint64Kind,
					protoreflect.Sint32Kind, protoreflect.Sint64Kind,
					protoreflect.Fixed32Kind, protoreflect.Fixed64Kind,
					protoreflect.Sfixed32Kind, protoreflect.Sfixed64Kind,
					protoreflect.StringKind:
				default:
					return fmt.Errorf("protoc-gen-blooder: map field %s.%s has unsupported key kind %s", msg.Desc.FullName(), f.Desc.Name(), keyF.Desc.Kind())
				}
				if valF.Desc.Kind() == protoreflect.GroupKind {
					return fmt.Errorf("protoc-gen-blooder: group field %s.%s is not supported", msg.Desc.FullName(), f.Desc.Name())
				}
			}
		}
	}
	return nil
}

// pascalCase converts a snake_case proto name to PascalCase for
// enum variant names (next_cursor -> NextCursor).
func pascalCase(s string) string {
	var b strings.Builder
	for _, part := range strings.Split(s, "_") {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]))
		b.WriteString(part[1:])
	}
	return b.String()
}

// oneofEnumName names the payload enum generated for a oneof: the
// message's flat name plus Kind, disambiguated by the oneof name
// when a message declares several oneofs.
func oneofEnumName(flat string, msg *protogen.Message, oo *protogen.Oneof) string {
	if len(msg.Oneofs) == 1 {
		return flat + "Kind"
	}
	return flat + pascalCase(string(oo.Desc.Name())) + "Kind"
}

// containingOneof returns the generated oneof a field belongs to,
// or nil for plain fields.
func containingOneof(msg *protogen.Message, f *protogen.Field) *protogen.Oneof {
	oo := f.Desc.ContainingOneof()
	if oo == nil {
		return nil
	}
	for _, cand := range msg.Oneofs {
		if cand.Desc == oo {
			return cand
		}
	}
	return nil
}

// messageStructFields is the generated struct layout: plain fields
// in declaration order, with each oneof collapsed to a single enum
// field (named after the oneof) at its first member's position.
type messageStructField struct {
	name  string
	typ   string
	def   string
	oneof *protogen.Oneof // non-nil for the enum field
}

func messageStructFields(c *genCtx, msg *protogen.Message) []messageStructField {
	flat := flattenName(msg.Desc)
	var out []messageStructField
	emitted := map[*protogen.Oneof]bool{}
	for _, f := range msg.Fields {
		if oo := containingOneof(msg, f); oo != nil {
			if emitted[oo] {
				continue
			}
			emitted[oo] = true
			enumName := oneofEnumName(flat, msg, oo)
			out = append(out, messageStructField{
				name:  fieldName(string(oo.Desc.Name())),
				typ:   enumName,
				def:   ".None",
				oneof: oo,
			})
			continue
		}
		out = append(out, messageStructField{
			name: fieldName(string(f.Desc.Name())),
			typ:  fieldBloodType(c, f),
			def:  defaultValue(c, f),
		})
	}
	return out
}

func collectPushMessages(file *protogen.File) []*protogen.Message {
	var out []*protogen.Message
	for _, msg := range file.Messages {
		name := string(msg.Desc.Name())
		if strings.HasPrefix(name, "Push") && name != "Push" {
			out = append(out, msg)
		}
	}
	return out
}

// sortedFields returns fields in ascending field-number order (the
// marshal emission order, matching vtproto).
func sortedFields(msg *protogen.Message) []*protogen.Field {
	fields := append([]*protogen.Field(nil), msg.Fields...)
	sort.Slice(fields, func(i, j int) bool { return fields[i].Desc.Number() < fields[j].Desc.Number() })
	return fields
}

// hasFloatChain reports whether msg (transitively, within the file)
// contains a float/double field; such types get no Eq derive.
func hasFloatChain(msg *protogen.Message, seen map[string]bool) bool {
	name := string(msg.Desc.FullName())
	if seen[name] {
		return false
	}
	seen[name] = true
	for _, f := range msg.Fields {
		switch f.Desc.Kind() {
		case protoreflect.FloatKind, protoreflect.DoubleKind:
			return true
		case protoreflect.MessageKind:
			// Only same-file messages are known at this level; be
			// conservative for nested cross-references by recursing
			// when the target is in this file's message set.
			for _, other := range msgFieldsOf(f) {
				if hasFloatChain(other, seen) {
					return true
				}
			}
		}
	}
	return false
}

func msgFieldsOf(f *protogen.Field) []*protogen.Message {
	if f.Message == nil {
		return nil
	}
	return []*protogen.Message{f.Message}
}

func emitMessage(b *strings.Builder, ctx *genCtx, msg *protogen.Message) {
	typeName := ctx.typeName(msg.Desc)
	flat := flattenName(msg.Desc)
	fields := messageStructFields(ctx, msg)

	for _, oo := range msg.Oneofs {
		emitOneofEnum(b, ctx, msg, flat, oo)
	}

	if !hasFloatChain(msg, map[string]bool{}) {
		b.WriteString("@derive(Eq)\n")
	}
	fmt.Fprintf(b, "pub struct %s {\n", flat)
	for _, f := range fields {
		fmt.Fprintf(b, "    %s: %s = %s,\n", f.name, f.typ, f.def)
	}
	b.WriteString("}\n\n")

	// new()
	fmt.Fprintf(b, "pub fn %s.new() -> %s {\n", typeName, typeName)
	if len(fields) == 0 {
		fmt.Fprintf(b, "    %s {}\n", flat)
	} else {
		var parts []string
		for _, f := range fields {
			parts = append(parts, fmt.Sprintf("%s: %s", f.name, f.def))
		}
		fmt.Fprintf(b, "    %s { %s }\n", flat, strings.Join(parts, ", "))
	}
	b.WriteString("}\n\n")

	emitMarshal(b, ctx, msg, flat)
	emitUnmarshal(b, ctx, msg, flat, typeName)
}

// emitOneofEnum emits the payload enum for one oneof: one variant
// per member (named by the PascalCase field name, carrying the
// member's Blood type) plus None for the unset state.
func emitOneofEnum(b *strings.Builder, ctx *genCtx, msg *protogen.Message, flat string, oo *protogen.Oneof) {
	if !hasFloatChain(msg, map[string]bool{}) {
		b.WriteString("@derive(Eq)\n")
	}
	fmt.Fprintf(b, "pub enum %s {\n", oneofEnumName(flat, msg, oo))
	for _, f := range oo.Fields {
		fmt.Fprintf(b, "    %s(%s),\n", pascalCase(string(f.Desc.Name())), baseBloodType(ctx, f))
	}
	b.WriteString("    None,\n}\n\n")
}

func emitMarshal(b *strings.Builder, ctx *genCtx, msg *protogen.Message, flat string) {
	fmt.Fprintf(b, "pub fn %s.marshal(m: %s) -> Vec<u8> {\n", flat, flat)
	b.WriteString("    let out: Vec<u8> = []\n")
	emittedOneofs := map[*protogen.Oneof]bool{}
	for _, f := range sortedFields(msg) {
		if oo := containingOneof(msg, f); oo != nil {
			if emittedOneofs[oo] {
				continue
			}
			emittedOneofs[oo] = true
			emitOneofMarshal(b, ctx, msg, flat, oo)
			continue
		}
		name := fieldName(string(f.Desc.Name()))
		expr := "m." + name
		if f.Desc.IsMap() {
			emitMapMarshal(b, ctx, f, expr)
			continue
		}
		if f.Desc.IsList() {
			emitRepeatedMarshal(b, ctx, f, expr)
			continue
		}
		line := singularMarshalLine(ctx, f, expr)
		if guard := zeroGuard(f, expr); guard != "" {
			fmt.Fprintf(b, "    if %s {\n        %s\n    }\n", guard, line)
		} else {
			fmt.Fprintf(b, "    %s\n", line)
		}
	}
	b.WriteString("    out\n}\n\n")
}

// alwaysMarshalLines returns unconditional put statements for one
// singular value into outVar: no proto3-default skipping (used for
// oneof members and map entries, where presence is meaningful).
func alwaysMarshalLines(ctx *genCtx, f *protogen.Field, valExpr, outVar string) []string {
	n := int(f.Desc.Number())
	switch f.Desc.Kind() {
	case protoreflect.StringKind:
		return []string{fmt.Sprintf("blooder.pb.put_str_always(mut %s, %du64, %s)", outVar, n, valExpr)}
	case protoreflect.BytesKind:
		return []string{fmt.Sprintf("blooder.pb.put_bytes_always(mut %s, %du64, %s.view_of())", outVar, n, valExpr)}
	case protoreflect.MessageKind:
		return []string{fmt.Sprintf("blooder.pb.put_len_msg(mut %s, %du64, %s.marshal())", outVar, n, valExpr)}
	default:
		line := strings.Replace(appendScalar(ctx, f, valExpr), "mut out", "mut "+outVar, 1)
		return []string{
			fmt.Sprintf("blooder.pb.put_tag(mut %s, %du64, %du64)", outVar, n, wireType(f)),
			line,
		}
	}
}

// emitOneofMarshal emits a match over the oneof enum field. Members
// are written unconditionally (oneof presence semantics: a set int64
// member with value 0 still goes on the wire).
func emitOneofMarshal(b *strings.Builder, ctx *genCtx, msg *protogen.Message, flat string, oo *protogen.Oneof) {
	fmt.Fprintf(b, "    match m.%s {\n", fieldName(string(oo.Desc.Name())))
	for _, f := range oo.Fields {
		variant := pascalCase(string(f.Desc.Name()))
		lines := alwaysMarshalLines(ctx, f, "v", "out")
		if len(lines) == 1 {
			fmt.Fprintf(b, "        .%s(v) => %s,\n", variant, lines[0])
		} else {
			fmt.Fprintf(b, "        .%s(v) => {\n", variant)
			for _, line := range lines {
				fmt.Fprintf(b, "            %s\n", line)
			}
			b.WriteString("        }\n")
		}
	}
	b.WriteString("        .None => {}\n    }\n")
}

// emitMapMarshal emits one length-delimited entry message per map
// pair (field 1 = key, field 2 = value). Both entry fields are
// written unconditionally, matching the Go generator (an empty key
// or value still goes on the wire). Keys are emitted in sorted
// order for deterministic bytes — Go's map order is random, and
// parsers accept any order — except bool keys, which have no order
// and emit in iteration order.
func emitMapMarshal(b *strings.Builder, ctx *genCtx, f *protogen.Field, expr string) {
	n := int(f.Desc.Number())
	keyF, valF := mapEntryFields(f)
	entryBody := func(indent string) {
		for _, ef := range []struct {
			f       *protogen.Field
			valExpr string
		}{{keyF, "k"}, {valF, "v"}} {
			for _, line := range alwaysMarshalLines(ctx, ef.f, ef.valExpr, "entry") {
				fmt.Fprintf(b, "%s%s\n", indent, line)
			}
		}
		fmt.Fprintf(b, "%sblooder.pb.put_len_msg(mut out, %du64, entry)\n", indent, n)
	}
	b.WriteString("    {\n")
	if keyF.Desc.Kind() != protoreflect.BoolKind {
		fmt.Fprintf(b, "        let mkeys: Vec<%s> = []\n", baseBloodType(ctx, keyF))
		b.WriteString("        for k in " + expr + ".keys_view() {\n            mkeys.push(k.clone())\n        }\n")
		b.WriteString("        let i = 1u64\n        while i < mkeys.len() {\n            let key = mkeys[i].clone()\n            let j = i\n            while j > 0u64 && mkeys[j - 1u64] > key {\n                mkeys[j] = mkeys[j - 1u64].clone()\n                j -= 1u64\n            }\n            mkeys[j] = key\n            i += 1u64\n        }\n")
		b.WriteString("        for k in mkeys.view_of() {\n")
		fmt.Fprintf(b, "            match %s.get_view(k) {\n                .Some(v) => {\n                    let entry: Vec<u8> = []\n", expr)
		entryBody("                    ")
		b.WriteString("                }\n                .None => {}\n            }\n        }\n")
	} else {
		b.WriteString("        for k in " + expr + ".keys_view() {\n")
		fmt.Fprintf(b, "            match %s.get_view(k) {\n                .Some(v) => {\n                    let entry: Vec<u8> = []\n", expr)
		entryBody("                    ")
		b.WriteString("                }\n                .None => {}\n            }\n        }\n")
	}
	b.WriteString("    }\n")
}

func emitRepeatedMarshal(b *strings.Builder, ctx *genCtx, f *protogen.Field, expr string) {
	n := int(f.Desc.Number())
	if isPackedKind(f) {
		b.WriteString("    {\n")
		b.WriteString("        let t: Vec<u8> = []\n")
		b.WriteString(fmt.Sprintf("        for e in %s.view_of() {\n", expr))
		// appendScalar writes into a variable named `out`; here the
		// accumulator is `t`, so rewrite the leading mut target.
		line := appendScalar(ctx, f, "e")
		line = strings.Replace(line, "mut out", "mut t", 1)
		fmt.Fprintf(b, "            %s\n", line)
		b.WriteString("        }\n")
		b.WriteString(fmt.Sprintf("        if t.len() > 0u64 {\n            blooder.pb.put_len_msg(mut out, %du64, t)\n        }\n", n))
		b.WriteString("    }\n")
		return
	}
	b.WriteString(fmt.Sprintf("    for e in %s.view_of() {\n", expr))
	switch f.Desc.Kind() {
	case protoreflect.StringKind:
		fmt.Fprintf(b, "        blooder.pb.put_str(mut out, %du64, e)\n", n)
	case protoreflect.BytesKind:
		fmt.Fprintf(b, "        blooder.pb.put_bytes(mut out, %du64, e.view_of())\n", n)
	case protoreflect.MessageKind:
		fmt.Fprintf(b, "        blooder.pb.put_len_msg(mut out, %du64, e.marshal())\n", n)
	}
	b.WriteString("    }\n")
}

func emitUnmarshal(b *strings.Builder, ctx *genCtx, msg *protogen.Message, flat, typeName string) {
	fields := messageStructFields(ctx, msg)
	fmt.Fprintf(b, "pub fn %s.unmarshal(data: [u8]) -> %s fails { std.Malformed } {\n", flat, typeName)
	b.WriteString("    let pos: u64 = 0\n")
	for _, f := range fields {
		fmt.Fprintf(b, "    let %s: %s = %s\n", f.name, f.typ, f.def)
	}
	b.WriteString("    loop {\n")
	b.WriteString("        if pos >= data.len() {\n            break\n        }\n")
	b.WriteString("        let (field_no, wire) = blooder.pb.read_tag(data, mut pos)?\n")
	b.WriteString("        match (field_no, wire) {\n")
	for _, f := range sortedFields(msg) {
		emitUnmarshalArms(b, ctx, msg, f)
	}
	b.WriteString("            _ => blooder.pb.skip_field(data, mut pos, wire)?,\n")
	b.WriteString("        }\n    }\n")
	var parts []string
	for _, f := range fields {
		parts = append(parts, fmt.Sprintf("%s: %s", f.name, f.name))
	}
	if len(parts) == 0 {
		fmt.Fprintf(b, "    %s {}\n", flat)
	} else {
		fmt.Fprintf(b, "    %s { %s }\n", flat, strings.Join(parts, ", "))
	}
	b.WriteString("}\n\n")
}

func emitUnmarshalArms(b *strings.Builder, ctx *genCtx, msg *protogen.Message, f *protogen.Field) {
	n := int(f.Desc.Number())
	name := fieldName(string(f.Desc.Name()))
	wt := wireType(f)
	if oo := containingOneof(msg, f); oo != nil {
		// Last member on the wire wins, per protobuf oneof semantics.
		fmt.Fprintf(b, "            (%du64, %du64) => %s = .%s(%s),\n", n, wt, fieldName(string(oo.Desc.Name())), pascalCase(string(f.Desc.Name())), readSingularExpr(ctx, f))
		return
	}
	if f.Desc.IsMap() {
		emitMapUnmarshalArm(b, ctx, f, name)
		return
	}
	if !f.Desc.IsList() {
		expr := readSingularExpr(ctx, f)
		fmt.Fprintf(b, "            (%du64, %du64) => %s = %s,\n", n, wt, name, expr)
		return
	}
	if isPackedKind(f) {
		// Packed arm (wire=2): decode a run of values.
		fmt.Fprintf(b, "            (%du64, 2u64) => {\n", n)
		b.WriteString("                let body = blooder.pb.read_len_bytes(data, mut pos)?\n")
		b.WriteString("                let p2: u64 = 0\n")
		b.WriteString("                loop {\n")
		b.WriteString("                    if p2 >= body.len() {\n                        break\n                    }\n")
		expr := readScalarExprPacked(f)
		fmt.Fprintf(b, "                    %s.push(%s)\n", name, expr)
		b.WriteString("                }\n")
		b.WriteString("            }\n")
		// Unpacked arm (natural wire type).
		fmt.Fprintf(b, "            (%du64, %du64) => %s.push(%s),\n", n, wt, name, readScalarExpr(f, "data"))
		return
	}
	// Repeated len-delimited (string/bytes/message): single arm.
	fmt.Fprintf(b, "            (%du64, 2u64) => %s.push(%s),\n", n, name, readSingularExpr(ctx, f))
}

// emitMapUnmarshalArm parses one map entry message (field 1 = key,
// field 2 = value; unknown entry fields skipped) and inserts the
// pair. A repeated key overwrites, per protobuf map semantics.
func emitMapUnmarshalArm(b *strings.Builder, ctx *genCtx, f *protogen.Field, name string) {
	n := int(f.Desc.Number())
	keyF, valF := mapEntryFields(f)
	fmt.Fprintf(b, "            (%du64, 2u64) => {\n", n)
	b.WriteString("                let ebody = blooder.pb.read_len_bytes(data, mut pos)?\n")
	b.WriteString("                let epos: u64 = 0\n")
	fmt.Fprintf(b, "                let ekey: %s = %s\n", baseBloodType(ctx, keyF), defaultValue(ctx, keyF))
	fmt.Fprintf(b, "                let eval: %s = %s\n", baseBloodType(ctx, valF), defaultValue(ctx, valF))
	b.WriteString("                loop {\n")
	b.WriteString("                    if epos >= ebody.len() {\n                        break\n                    }\n")
	b.WriteString("                    let (efield, ew) = blooder.pb.read_tag(ebody.view_of(), mut epos)?\n")
	b.WriteString("                    match (efield, ew) {\n")
	for _, ef := range []struct {
		f    *protogen.Field
		var_ string
		no   int
	}{{keyF, "ekey", 1}, {valF, "eval", 2}} {
		expr := readSingularExprAt(ctx, ef.f, "ebody.view_of()", "epos")
		fmt.Fprintf(b, "                        (%du64, %du64) => %s = %s,\n", ef.no, wireType(ef.f), ef.var_, expr)
	}
	b.WriteString("                        _ => blooder.pb.skip_field(ebody.view_of(), mut epos, ew)?,\n")
	b.WriteString("                    }\n                }\n")
	fmt.Fprintf(b, "                %s.insert(ekey, eval)\n", name)
	b.WriteString("            }\n")
}

func readSingularExpr(ctx *genCtx, f *protogen.Field) string {
	return readSingularExprAt(ctx, f, "data", "pos")
}

// readSingularExprAt reads one singular value from dataExpr at the
// mutable cursor variable posVar.
func readSingularExprAt(ctx *genCtx, f *protogen.Field, dataExpr, posVar string) string {
	if f.Desc.Kind() == protoreflect.MessageKind {
		t := ctx.typeName(f.Message.Desc)
		return fmt.Sprintf("%s.unmarshal(blooder.pb.read_len_bytes(%s, mut %s)?.view_of())?", t, dataExpr, posVar)
	}
	s := readScalarExpr(f, dataExpr)
	if posVar != "pos" {
		s = strings.ReplaceAll(s, "mut pos", "mut "+posVar)
	}
	return s
}

// readScalarExprPacked reads from the packed body using p2 as cursor.
func readScalarExprPacked(f *protogen.Field) string {
	s := readScalarExpr(f, "body.view_of()")
	// readScalarExpr uses `mut pos`; packed decoding uses p2.
	s = strings.ReplaceAll(s, "mut pos", "mut p2")
	return s
}

// ---- handler services + dispatchers --------------------------------------

func handlerServiceName(svc *protogen.Service) string {
	return string(svc.Desc.Name()) + "Handler"
}

func methodPath(svc *protogen.Service, m *protogen.Method) string {
	return fmt.Sprintf("/%s/%s", svc.Desc.FullName(), m.Desc.Name())
}

func emitHandlerService(b *strings.Builder, ctx *genCtx, svc *protogen.Service) {
	fmt.Fprintf(b, "/// Handler service for %s (implement with a layer in the app's rpc package).\n", svc.Desc.FullName())
	fmt.Fprintf(b, "pub shareable service %s {\n", handlerServiceName(svc))
	for _, m := range svc.Methods {
		if m.Desc.IsStreamingClient() {
			continue // client-streaming is not supported (blooder parity)
		}
		mname := methodName(m)
		req := ctx.typeName(m.Input.Desc)
		if m.Desc.IsStreamingServer() {
			fmt.Fprintf(b, "    fn %s(ctx: blooder.rpc.Ctx, src: std.tasks.CancelSource, req: %s, poster: blooder.rpc.Poster)\n", mname, req)
		} else {
			resp := ctx.typeName(m.Output.Desc)
			fmt.Fprintf(b, "    fn %s(req: %s) -> %s fails { blooder.rpc.RpcError }\n", mname, req, resp)
		}
	}
	b.WriteString("}\n\n")
}

func emitDispatcher(b *strings.Builder, ctx *genCtx, svc *protogen.Service) {
	hasStreaming := false
	for _, m := range svc.Methods {
		if m.Desc.IsStreamingServer() && !m.Desc.IsStreamingClient() {
			hasStreaming = true
		}
	}
	ctxParam := "ctx"
	srcParam := "src"
	if !hasStreaming {
		ctxParam = "_ctx"
		srcParam = "_src"
	}
	fnName := "dispatch_" + snake(string(svc.Desc.Name()))
	fmt.Fprintf(b, "/// Routes RpcRequests for %s. Returns false when no path matches\n", svc.Desc.FullName())
	b.WriteString("/// (the caller then tries the next service or posts 404). The\n")
	b.WriteString("/// Poster is borrowed; the caller finishes it exactly once.\n")
	fmt.Fprintf(b, "pub fn %s(%s: blooder.rpc.Ctx, %s: std.tasks.CancelSource, req: blooder.pb.RpcRequest, poster: blooder.rpc.Poster) -> bool needs { %s, blooder.rpc.Transport, std.tasks.Tasks } {\n",
		fnName, ctxParam, srcParam, handlerServiceName(svc))
	malformed := `{ poster.emit(blooder.rpc.error_response(400, "malformed request")); return true }`
	for _, m := range svc.Methods {
		if m.Desc.IsStreamingClient() {
			continue
		}
		mname := methodName(m)
		reqType := ctx.typeName(m.Input.Desc)
		path := methodPath(svc, m)
		fmt.Fprintf(b, "    if req.path == \"%s\" {\n", path)
		if m.Desc.IsStreamingServer() {
			fmt.Fprintf(b, "        // blooder:streaming-path %s\n", path)
		}
		fmt.Fprintf(b, "        let msg = %s.unmarshal(req.payload.view_of()) catch { _ => %s }\n", reqType, malformed)
		if m.Desc.IsStreamingServer() {
			fmt.Fprintf(b, "        %s.%s(ctx, src, msg, poster)\n", handlerServiceName(svc), mname)
		} else {
			fmt.Fprintf(b, "        let resp = %s.%s(msg) catch { e => { poster.emit(blooder.rpc.error_response(e.code, e.message)); return true } }\n", handlerServiceName(svc), mname)
			b.WriteString("        poster.emit_payload(resp.marshal())\n")
		}
		b.WriteString("        return true\n    }\n")
	}
	b.WriteString("    false\n}\n\n")
}

func emitReverseCallers(b *strings.Builder, ctx *genCtx, svc *protogen.Service) {
	base := strings.TrimSuffix(string(svc.Desc.Name()), "ReverseService")
	for _, m := range svc.Methods {
		if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
			continue
		}
		fnName := snake(base) + "_reverse_" + snake(string(m.Desc.Name()))
		path := methodPath(svc, m)
		reqType := ctx.typeName(m.Input.Desc)
		respType := ctx.typeName(m.Output.Desc)
		fmt.Fprintf(b, "/// Reverse-calls Dart for %s and waits for the reply.\n", path)
		fmt.Fprintf(b, "pub fn %s(ctx: blooder.rpc.Ctx, src: std.tasks.CancelSource, req: %s) -> %s needs { blooder.rpc.Transport, std.tasks.Tasks } fails { blooder.rpc.RpcError } {\n", fnName, reqType, respType)
		fmt.Fprintf(b, "    let reply = blooder.rpc.reverse_call(ctx, src, blooder.pb.Push { type_: \"%s\", payload: req.marshal(), reverse_port: 0 })\n", path)
		b.WriteString("    match reply {\n")
		fmt.Fprintf(b, "        .Some(bytes) => %s.unmarshal(bytes.view_of()) catch { _ => fail blooder.rpc.RpcError { code: 400, message: \"malformed reverse response\" } },\n", respType)
		b.WriteString("        .None => fail blooder.rpc.RpcError { code: 500, message: \"reverse call failed\" },\n")
		b.WriteString("    }\n}\n\n")
	}
}

func emitPushHelper(b *strings.Builder, ctx *genCtx, msg *protogen.Message, file *protogen.File) {
	typeName := ctx.typeName(msg.Desc)
	fnName := "send_" + snake(string(msg.Desc.Name()))
	full := string(msg.Desc.FullName())
	fmt.Fprintf(b, "/// Sends a %s to Dart as a fire-and-forget push.\n", msg.Desc.Name())
	fmt.Fprintf(b, "pub fn %s(ctx: blooder.rpc.Ctx, msg: %s) -> bool needs { blooder.rpc.Transport } {\n", fnName, typeName)
	fmt.Fprintf(b, "    blooder.rpc.push(ctx, blooder.pb.Push { type_: \"%s\", payload: msg.marshal(), reverse_port: 0 })\n", full)
	b.WriteString("}\n\n")
}

// ---- hot path -------------------------------------------------------------

// isHot reports whether the method carries `(blooder.hot) = true`. The
// option is field 50001 of MethodOptions in blooder/options.proto; the
// plugin binary does not link blooder's generated pb package, so the
// extension arrives as an unknown field and is scanned directly.
func isHot(m *protogen.Method) bool {
	opts := m.Desc.Options()
	if opts == nil {
		return false
	}
	unknown := opts.ProtoReflect().GetUnknown()
	for len(unknown) > 0 {
		num, typ, n := protowire.ConsumeTag(unknown)
		if n < 0 {
			return false
		}
		unknown = unknown[n:]
		if typ == protowire.VarintType {
			v, nn := protowire.ConsumeVarint(unknown)
			if nn < 0 {
				return false
			}
			if num == 50001 && v == 1 {
				return true
			}
			unknown = unknown[nn:]
			continue
		}
		nn := protowire.ConsumeFieldValue(num, typ, unknown)
		if nn < 0 {
			return false
		}
		unknown = unknown[nn:]
	}
	return false
}

type hotMethod struct {
	service *protogen.Service
	method  *protogen.Method
	req     hotlayout.Layout
	resp    hotlayout.Layout
}

func collectHotMethods(services []*protogen.Service) []hotMethod {
	var out []hotMethod
	for _, svc := range services {
		for _, m := range svc.Methods {
			if m.Desc.IsStreamingClient() || m.Desc.IsStreamingServer() {
				continue
			}
			if !isHot(m) {
				continue
			}
			req, err := hotlayout.Compute(m.Input.Desc)
			if err != nil {
				continue
			}
			resp, err := hotlayout.Compute(m.Output.Desc)
			if err != nil {
				continue
			}
			out = append(out, hotMethod{service: svc, method: m, req: req, resp: resp})
		}
	}
	return out
}

func hotHelperSuffix(goType string) string {
	switch goType {
	case "bool":
		return "bool"
	case "int32":
		return "i32"
	case "uint32":
		return "u32"
	case "int64":
		return "i64"
	case "uint64":
		return "u64"
	case "float32":
		return "f32"
	case "float64":
		return "f64"
	}
	return "i32"
}

func protogenFieldGoName(m *protogen.Message, num protoreflect.FieldNumber) string {
	for _, f := range m.Fields {
		if f.Desc.Number() == num {
			return fieldName(string(f.Desc.Name()))
		}
	}
	return ""
}

func renderHotFile(ctx *genCtx, hot []hotMethod) string {
	var b strings.Builder
	b.WriteString("// Code generated by protoc-gen-blooder. DO NOT EDIT.\n")
	b.WriteString("// Packed hot-path functions (native-only by construction; the web\n")
	b.WriteString("// build uses the protobuf envelope for the same methods).\n\n")
	fmt.Fprintf(&b, "namespace %s\n\n", ctx.namespace())
	for _, hm := range hot {
		emitHotFunc(&b, ctx, hm)
	}
	return b.String()
}

func emitHotFunc(b *strings.Builder, ctx *genCtx, hm hotMethod) {
	svc := hm.service
	m := hm.method
	fnName := "hot_" + snake(string(svc.Desc.Name())) + "_" + snake(string(m.Desc.Name()))
	exportName := string(svc.Desc.Name()) + "_" + string(m.Desc.Name())
	handler := handlerServiceName(svc)
	reqType := ctx.typeName(m.Input.Desc)
	reqFlat := flattenName(m.Input.Desc)
	respFlat := flattenName(m.Output.Desc)

	fmt.Fprintf(b, "// blooder:hot-export %s %s %s\n", exportName, fnName, handler)
	fmt.Fprintf(b, "pub fn %s(req: Option<std.ffi.Ptr<u8>>, resp: Option<std.ffi.MutPtr<u8>>) -> i32 needs { %s, std.Unsafe } {\n", fnName, handler)
	b.WriteString("    match (req, resp) {\n")
	b.WriteString("        (.Some(r), .Some(w)) => {\n")
	// Request literal from packed offsets.
	if len(hm.req.Fields) == 0 {
		fmt.Fprintf(b, "            let msg = %s.new()\n", reqFlat)
	} else {
		var parts []string
		for _, f := range hm.req.Fields {
			fname := protogenFieldGoName(m.Input, f.Number)
			parts = append(parts, fmt.Sprintf("%s: blooder.hotlayout.read_%s(r, %du64)", fname, hotHelperSuffix(f.GoType), f.Offset))
		}
		fmt.Fprintf(b, "            let msg = %s { %s }\n", reqFlat, strings.Join(parts, ", "))
	}
	mname := snake(string(m.Desc.Name()))
	fmt.Fprintf(b, "            let resp_msg = %s.%s(msg) catch { _ => return 1 }\n", handler, mname)
	for _, f := range hm.resp.Fields {
		fname := protogenFieldGoName(m.Output, f.Number)
		fmt.Fprintf(b, "            blooder.hotlayout.write_%s(w, %du64, resp_msg.%s)\n", hotHelperSuffix(f.GoType), f.Offset, fname)
	}
	if len(hm.resp.Fields) == 0 {
		b.WriteString("            let _ = w\n")
		b.WriteString("            let _ = resp_msg\n")
	}
	_ = respFlat
	_ = reqType
	b.WriteString("            0\n        }\n")
	b.WriteString("        _ => 1,\n")
	b.WriteString("    }\n}\n\n")
}
