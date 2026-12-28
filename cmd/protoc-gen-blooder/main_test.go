package main

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
)

// hotOptions returns MethodOptions carrying (blooder.hot)=true as an
// unknown field 50001, matching how protoc delivers the extension
// when the plugin binary does not link blooder's generated pb.
func hotOptions() *descriptorpb.MethodOptions {
	opts := &descriptorpb.MethodOptions{}
	unknown := protowire.AppendTag(nil, 50001, protowire.VarintType)
	unknown = protowire.AppendVarint(unknown, 1)
	opts.ProtoReflect().SetUnknown(unknown)
	return opts
}

// buildRequest builds a CodeGeneratorRequest for package test with
// message M{v} and service S{Do, Watch?} (Watch server-streaming).
func buildRequest(fieldType descriptorpb.FieldDescriptorProto_Type, hot, streaming bool) *pluginpb.CodeGeneratorRequest {
	methods := []*descriptorpb.MethodDescriptorProto{{
		Name:       proto.String("Do"),
		InputType:  proto.String(".test.M"),
		OutputType: proto.String(".test.M"),
		Options:    hotOptionsOrEmpty(hot),
	}}
	if streaming {
		methods = append(methods, &descriptorpb.MethodDescriptorProto{
			Name:            proto.String("Watch"),
			InputType:       proto.String(".test.M"),
			OutputType:      proto.String(".test.M"),
			ServerStreaming: proto.Bool(true),
		})
	}
	fd := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("test.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		Options: &descriptorpb.FileOptions{GoPackage: proto.String("example.com/test/pb")},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("M"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name:   proto.String("v"),
				Number: proto.Int32(1),
				Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:   fieldType.Enum(),
			}},
		}},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name:   proto.String("S"),
			Method: methods,
		}},
	}
	return &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{"test.proto"},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{fd},
	}
}

func hotOptionsOrEmpty(hot bool) *descriptorpb.MethodOptions {
	if hot {
		return hotOptions()
	}
	return &descriptorpb.MethodOptions{}
}

func generateBloodFiles(t *testing.T, req *pluginpb.CodeGeneratorRequest) (map[string]string, error) {
	t.Helper()
	gen, err := protogen.Options{}.New(req)
	if err != nil {
		t.Fatalf("protogen.New: %v", err)
	}
	for _, f := range gen.Files {
		if !f.Generate {
			continue
		}
		if err := generateFile(gen, f, "testapp"); err != nil {
			return nil, err
		}
	}
	resp := gen.Response()
	if resp.GetError() != "" {
		t.Fatalf("plugin error: %s", resp.GetError())
	}
	out := map[string]string{}
	for _, f := range resp.GetFile() {
		out[f.GetName()] = f.GetContent()
	}
	return out, nil
}

func findSuffix(files map[string]string, suffix string) (string, bool) {
	for name, content := range files {
		if strings.HasSuffix(name, suffix) {
			return content, true
		}
	}
	return "", false
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestPluginGeneratesHandlerAndHotFile(t *testing.T) {
	files, err := generateBloodFiles(t, buildRequest(
		descriptorpb.FieldDescriptorProto_TYPE_INT32, true, true))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	blooder, ok := findSuffix(files, ".blooder.blood")
	if !ok {
		t.Fatalf("missing .blooder.blood; files: %v", keys(files))
	}
	for _, want := range []string{
		"pub struct M {",
		"pub fn M.marshal(m: M) -> Vec<u8>",
		"pub fn M.unmarshal(data: [u8]) -> M fails { std.Malformed }",
		"pub shareable service SHandler {",
		"pub fn dispatch_s(",
		// Streaming handler keeps the Poster-based signature.
		"fn watch(ctx: blooder.rpc.Ctx, src: std.tasks.CancelSource, req: M, poster: blooder.rpc.Poster)",
		// blooder:streaming-path /test.S/Watch",
		"blooder:streaming-path /test.S/Watch",
	} {
		if !strings.Contains(blooder, want) {
			t.Errorf(".blooder.blood missing %q", want)
		}
	}
	hot, ok := findSuffix(files, ".hot.blood")
	if !ok {
		t.Fatalf("missing .hot.blood; files: %v", keys(files))
	}
	for _, want := range []string{
		"blooder:hot-export S_Do hot_s_do SHandler",
		"pub fn hot_s_do(",
		"blooder.hotlayout.read_i32(r, 0u64)",
		"blooder.hotlayout.write_i32(w, 0u64, resp_msg.v)",
	} {
		if !strings.Contains(hot, want) {
			t.Errorf(".hot.blood missing %q:\n%s", want, hot)
		}
	}
}

func TestPluginSkipsIneligibleHotMethod(t *testing.T) {
	files, err := generateBloodFiles(t, buildRequest(
		descriptorpb.FieldDescriptorProto_TYPE_STRING, true, false))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if _, ok := findSuffix(files, ".hot.blood"); ok {
		t.Fatalf("ineligible hot method must not produce a .hot.blood")
	}
	if _, ok := findSuffix(files, ".blooder.blood"); !ok {
		t.Fatalf("the service handler must still be generated")
	}
}

func TestPluginNoHotWhenOptionAbsent(t *testing.T) {
	files, err := generateBloodFiles(t, buildRequest(
		descriptorpb.FieldDescriptorProto_TYPE_INT32, false, false))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if _, ok := findSuffix(files, ".hot.blood"); ok {
		t.Fatalf("a scalar method without the option must not produce a .hot.blood")
	}
}

// TestPluginReverseAndPush covers *ReverseService callers and Push*
// fire-and-forget helpers (blooder parity).
func TestPluginReverseAndPush(t *testing.T) {
	fd := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("rev.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		Options: &descriptorpb.FileOptions{GoPackage: proto.String("example.com/test/pb")},
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("M"), Field: []*descriptorpb.FieldDescriptorProto{{
				Name:   proto.String("v"),
				Number: proto.Int32(1),
				Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:   descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			}}},
			{Name: proto.String("PushTick"), Field: []*descriptorpb.FieldDescriptorProto{{
				Name:   proto.String("n"),
				Number: proto.Int32(1),
				Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:   descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum(),
			}}},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: proto.String("EchoReverseService"),
			Method: []*descriptorpb.MethodDescriptorProto{{
				Name:       proto.String("Ask"),
				InputType:  proto.String(".test.M"),
				OutputType: proto.String(".test.M"),
			}},
		}},
	}
	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{"rev.proto"},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{fd},
	}
	files, err := generateBloodFiles(t, req)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	content, ok := findSuffix(files, ".blooder.blood")
	if !ok {
		t.Fatalf("missing .blooder.blood; files: %v", keys(files))
	}
	for _, want := range []string{
		"pub fn echo_reverse_ask(ctx: blooder.rpc.Ctx, src: std.tasks.CancelSource, req: M) -> M fails { blooder.rpc.RpcError }",
		"blooder.rpc.reverse_call(ctx, src, blooder.pb.Push { type_: \"/test.EchoReverseService/Ask\"",
		"pub fn send_push_tick(ctx: blooder.rpc.Ctx, msg: PushTick) -> bool",
		"type_: \"test.PushTick\"",
	} {
		if !strings.Contains(content, want) {
			t.Errorf(".blooder.blood missing %q:\n%s", want, content)
		}
	}
}

// TestPluginRepeatedPacked checks repeated scalar fields get both the
// packed and unpacked decode arms and packed encode.
func TestPluginRepeatedPacked(t *testing.T) {
	fd := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("rep.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		Options: &descriptorpb.FileOptions{GoPackage: proto.String("example.com/test/pb")},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("M"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name:   proto.String("xs"),
				Number: proto.Int32(1),
				Label:  descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
				Type:   descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
			}},
		}},
	}
	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{"rep.proto"},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{fd},
	}
	files, err := generateBloodFiles(t, req)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	content, _ := findSuffix(files, ".blooder.blood")
	for _, want := range []string{
		"xs: Vec<i32> = []",
		"blooder.pb.put_len_msg(mut out, 1u64, t)",
		"(1u64, 2u64) => {",
		"(1u64, 0u64) => xs.push(",
	} {
		if !strings.Contains(content, want) {
			t.Errorf(".blooder.blood missing %q:\n%s", want, content)
		}
	}
	// The packed-arm cursor must be p2, not pos.
	if strings.Contains(content, "p2 >= body.len()") == false {
		t.Errorf("packed decode loop missing p2 cursor")
	}
	_ = protoreflect.FieldNumber(0)
}

func TestPluginRejectsOneof(t *testing.T) {
	fd := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("oneof.proto"),
		Package: proto.String("test"),
		Syntax:  proto.String("proto3"),
		Options: &descriptorpb.FileOptions{GoPackage: proto.String("example.com/test/pb")},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name:      proto.String("M"),
			OneofDecl: []*descriptorpb.OneofDescriptorProto{{Name: proto.String("choice")}},
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name:       proto.String("a"),
				Number:     proto.Int32(1),
				Label:      descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:       descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
				OneofIndex: proto.Int32(0),
			}},
		}},
	}
	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{"oneof.proto"},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{fd},
	}
	if _, err := generateBloodFiles(t, req); err == nil {
		t.Fatalf("oneof fields must be rejected")
	}
}
