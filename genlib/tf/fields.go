package tf

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// NameField is the AIP resource name field: always present, always
// server-computed, and the Terraform ID.
const NameField = "name"

// FieldKind classifies a proto field into the Terraform attribute shape it
// generates. Shapes outside this set (bytes, real oneofs, non-string maps,
// lists of scalars other than strings, and messages nested more than one
// level deep) are not yet supported and fail generation loudly.
type FieldKind int

const (
	// FieldString is a proto string.
	FieldString FieldKind = iota
	// FieldBool is a proto bool.
	FieldBool
	// FieldInt64 is any proto integer kind, widened to types.Int64.
	FieldInt64
	// FieldFloat64 is a proto float or double.
	FieldFloat64
	// FieldEnum is a proto enum, surfaced as a string with a OneOf validator.
	FieldEnum
	// FieldTimestamp is a google.protobuf.Timestamp, surfaced as RFC 3339.
	FieldTimestamp
	// FieldDuration is a google.protobuf.Duration, surfaced as a string in
	// Go duration syntax ("5s", "1.5s", "500ms") and read back in protojson
	// form unless the written spelling already denotes the same length.
	FieldDuration
	// FieldStringList is a repeated string.
	FieldStringList
	// FieldStringMap is a map<string, string>.
	FieldStringMap
	// FieldAny is a google.protobuf.Any, surfaced as jsontypes.Normalized
	// holding the protojson encoding (with "@type").
	FieldAny
	// FieldStruct is a google.protobuf.Struct, surfaced as
	// jsontypes.Normalized holding a JSON object.
	FieldStruct
	// FieldJSONMessage is any other message field declared in the JSON
	// list, surfaced as jsontypes.Normalized holding its protojson
	// encoding.
	FieldJSONMessage
	// FieldNestedMessage is a singular message field left out of the JSON
	// list, surfaced as a SingleNestedAttribute over the message's own
	// fields. It nests one level: a message inside one of those fields
	// belongs on the JSON lane.
	FieldNestedMessage
	// FieldRepeatedMessage is a repeated message field left out of the JSON
	// list, surfaced as a ListNestedAttribute: one object per element over
	// the message's own fields. It nests one level, like FieldNestedMessage.
	FieldRepeatedMessage
	// FieldJSONList is a repeated message field declared in the JSON list,
	// surfaced as jsontypes.Normalized holding a JSON array of each
	// element's protojson encoding.
	FieldJSONList
)

// Field is the normalized view of one proto field: proto identity, Go
// binding, Terraform attribute shape, and resolved behavior.
type Field struct {
	// ProtoName is the proto field name (snake_case); it doubles as the
	// Terraform attribute name.
	ProtoName string
	// GoName is the Go struct field name on the pb type.
	GoName string
	// Kind is the Terraform attribute shape.
	Kind FieldKind
	// GoType is the Go struct field type; used to emit casts for narrow
	// integers and to qualify enum types.
	GoType reflect.Type
	// EnumValues holds the proto enum value names for FieldEnum.
	EnumValues []string
	// Nested holds the nested message's own normalized fields for
	// FieldNestedMessage and FieldRepeatedMessage, in proto field-number
	// order.
	Nested []Field

	Required  bool
	Computed  bool
	Immutable bool
	Sensitive bool
	// InputOnly marks a field the API consumes but never echoes back: it
	// is Optional but never Computed, and reads leave it untouched.
	InputOnly bool
	// Clearable marks an optional field the server stores as sent and never
	// fills itself: Optional alone, so removing it plans null and clears it.
	// A plain (non-presence) bool is Optional and Computed with a default of
	// false instead: removing it plans false, which proto3 sends and reads
	// back as false.
	Clearable bool
	// Volatile marks a computed field the server rewrites on every write:
	// no UseStateForUnknown, so an update plans it unknown.
	Volatile bool
	// Reference is what the field references when it holds another
	// resource's id, validated by prefix; nil otherwise.
	Reference *Reference
	// ID marks the field Resource.IDField names: the resource's own id.
	ID bool
	// ParentID marks a field that carries one of the resource's scope
	// identifiers ("site_id" on a lane under sites/{site_id}): one
	// attribute with the identifier, read from the entity and never sent in
	// it.
	ParentID bool
	// Description is what the field is, from its proto comment or the
	// entry's override. Config data source inputs only.
	Description string
	// Values is the fixed set a string config field takes; nil otherwise.
	Values *Values
	// Presence marks a proto3 `optional` scalar (a pointer in Go): null in
	// Terraform is nil on the wire and the reverse, so an unset value is
	// told apart from the zero value. Bool and integer kinds only, for now.
	Presence bool
}

// TfName returns the Terraform attribute name for the field.
func (f Field) TfName() string {
	return f.ProtoName
}

// entityType returns the entry's message struct type, unwrapping a pointer
// if the spec declared one.
func entityType(e Entry) reflect.Type {
	t := e.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		panic(fmt.Sprintf("entry type %s is not a struct", e.Type))
	}
	return t
}

// NormalizeFields reads the entry's message descriptor via protoreflect and
// returns the normalized field list in proto field-number order, with the
// Resource marker's behavior lists resolved and validated. It panics on any
// shape or marker reference it cannot handle — generation failures must be
// loud.
func NormalizeFields(e Entry, res Resource) []Field {

	t := entityType(e)

	msg, ok := reflect.New(t).Interface().(proto.Message)
	if !ok {
		panic(fmt.Sprintf("entry type %s is not a proto.Message", t))
	}

	if len(res.WriteOnly) > 0 {
		panic(fmt.Sprintf("%s: WriteOnly fields are not yet supported", t.Name()))
	}

	desc := msg.ProtoReflect().Descriptor()
	fds := desc.Fields()

	byName := map[string]*Field{}
	res.validateFieldNames(t.Name(), fds)

	jsonSet := map[string]bool{}
	for _, n := range res.JSON {
		jsonSet[n] = true
	}

	fields := make([]Field, 0, fds.Len())

	for i := 0; i < fds.Len(); i++ {
		fields = append(fields, normalizeField(t, fds.Get(i), jsonSet, true))
		byName[fields[i].ProtoName] = &fields[i]
	}

	checkJSONKinds(t.Name(), res, byName)

	if _, ok := byName[NameField]; !ok {
		panic(fmt.Sprintf("%s: message has no %q field; tfinfra requires AIP-shaped resources", t.Name(), NameField))
	}
	byName[NameField].Computed = true

	applyBehavior(t.Name(), res, byName)
	applyIDField(t.Name(), res, byName)
	applyParentIDs(t.Name(), res, byName)
	applyReferences(t.Name(), res.References, byName)

	return fields
}

// checkJSONKinds refuses a JSON marker on a field with no JSON lane.
func checkJSONKinds(entity string, res Resource, byName map[string]*Field) {
	for _, n := range res.JSON {
		switch byName[n].Kind {
		case FieldAny, FieldStruct, FieldJSONMessage, FieldJSONList:
		default:
			panic(fmt.Sprintf("%s.%s: JSON marker applies only to message-typed fields", entity, n))
		}
	}
}

// applyIDField marks the field Resource.IDField names as the resource's
// id: a required, replace-on-change input, or an optional one when it is
// also Computed (the API mints an id when the create leaves it empty).
func applyIDField(entity string, res Resource, byName map[string]*Field) {

	if res.IDField == "" {
		return
	}

	f, ok := byName[res.IDField]
	switch {
	case !ok:
		panic(fmt.Sprintf("%s: IDField references unknown field %q", entity, res.IDField))
	case res.CallerNamed:
		panic(fmt.Sprintf("%s: IDField and CallerNamed are exclusive; IDField already makes the id the caller's", entity))
	case f.ProtoName == NameField:
		panic(fmt.Sprintf("%s: IDField cannot be %q; that is CallerNamed", entity, NameField))
	case f.Kind != FieldString:
		panic(fmt.Sprintf("%s.%s: IDField must be a string field", entity, f.ProtoName))
	case f.InputOnly || f.Sensitive || f.Clearable:
		panic(fmt.Sprintf("%s.%s: IDField cannot be input-only, sensitive or clearable; it is read back from every name", entity, f.ProtoName))
	}

	f.ID = true
	f.Immutable = true
	if f.Computed {
		// Optional+Computed: the default attribute shape, kept from churning
		// to unknown by UseStateForUnknown, and sent when it is set.
		f.Computed = false
		return
	}
	f.Required = true
}

// takesInputBehavior is a field given any behavior of a practitioner's
// input, which a field carrying a parent identifier cannot take.
func (f Field) takesInputBehavior() bool {
	return f.Required || f.Immutable || f.InputOnly || f.Sensitive || f.Clearable
}

// applyParentIDs marks the fields that carry one of the resource's scope
// identifiers under the identifier's own name. The parent path is what
// carries the value to the API, so the field takes no behavior of its own
// beyond Computed, which it is in effect anyway.
func applyParentIDs(entity string, res Resource, byName map[string]*Field) {

	for _, attr := range res.Scope.IdentifierAttributes() {
		f, ok := byName[attr]
		if !ok {
			continue
		}
		switch {
		case f.Kind != FieldString:
			panic(fmt.Sprintf("%s.%s: a field carrying the parent identifier must be a string", entity, attr))
		case f.ID:
			panic(fmt.Sprintf("%s.%s: the id field cannot also be a parent identifier", entity, attr))
		case f.takesInputBehavior():
			panic(fmt.Sprintf("%s.%s: carries the parent identifier, so it takes no behavior but Computed; the parent path sets it", entity, attr))
		}
		if _, ok := res.References[attr]; ok {
			panic(fmt.Sprintf("%s.%s: carries the parent identifier; validate it through Spec.ScopeReferences instead", entity, attr))
		}
		f.ParentID = true
		f.Computed = false
	}
}

// NormalizeConfigFields is the variant for ConfigDataSource entries: config
// messages carry no AIP name and no behavior beyond Required.
func NormalizeConfigFields(e Entry, cds ConfigDataSource) []Field {

	t := entityType(e)

	if _, ok := reflect.New(t).Interface().(proto.Message); !ok {
		panic(fmt.Sprintf("entry type %s is not a proto.Message", t))
	}

	msg := reflect.New(t).Interface().(proto.Message)
	fds := msg.ProtoReflect().Descriptor().Fields()

	jsonSet := map[string]bool{}
	for _, n := range cds.JSON {
		jsonSet[n] = true
	}

	fields := make([]Field, 0, fds.Len())
	for i := 0; i < fds.Len(); i++ {
		fields = append(fields, normalizeField(t, fds.Get(i), jsonSet, true))
	}

	// Omitted fields go first, so any other option naming one panics as
	// an unknown field.
	fields = applyOmit(t.Name(), fields, cds.Omit)

	valid := map[string]*Field{}
	for i := range fields {
		valid[fields[i].ProtoName] = &fields[i]
	}

	mark := func(list []string, label string, apply func(f *Field)) {
		for _, n := range list {
			f, ok := valid[n]
			if !ok {
				panic(fmt.Sprintf("%s: %s references unknown field %q", t.Name(), label, n))
			}
			apply(f)
		}
	}
	mark(cds.Required, "Required", func(f *Field) { f.Required = true })
	mark(cds.Sensitive, "Sensitive", func(f *Field) { f.Sensitive = true })
	applyReferences(t.Name(), cds.References, valid)
	applyValues(t.Name(), cds.Values, valid)
	applyDescriptions(t, fields, "", cds.Descriptions)
	for p := range cds.Descriptions {
		if !hasFieldPath(fields, p) {
			panic(fmt.Sprintf("%s: Descriptions references unknown field %q", t.Name(), p))
		}
	}

	return fields
}

// applyDescriptions sets each field's description, nested fields included:
// the override at its dotted path when there is one, otherwise its proto
// comment.
func applyDescriptions(t reflect.Type, fields []Field, prefix string, overrides map[string]string) {

	for i := range fields {
		f := &fields[i]
		if d, ok := overrides[prefix+f.ProtoName]; ok {
			f.Description = d
		} else {
			f.Description = fieldComments.For(t, f.GoName)
		}
		if len(f.Nested) > 0 {
			applyDescriptions(messageStruct(f.GoType), f.Nested, prefix+f.ProtoName+".", overrides)
		}
	}
}

// messageStruct is the struct type behind a message field's Go type
// (*M or []*M).
func messageStruct(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Slice || t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// applyOmit is fields without the ones at the dotted paths in omit.
func applyOmit(entity string, fields []Field, omit []string) []Field {
	for _, p := range omit {
		if !hasFieldPath(fields, p) {
			panic(fmt.Sprintf("%s: Omit references unknown field %q", entity, p))
		}
		fields = omitFieldPath(fields, p)
	}
	return fields
}

// omitFieldPath is fields without the one at the dotted path. A nested
// message keeps its other fields.
func omitFieldPath(fields []Field, path string) []Field {
	name, rest, nested := strings.Cut(path, ".")
	out := make([]Field, 0, len(fields))
	for _, f := range fields {
		switch {
		case f.ProtoName != name:
		case !nested:
			continue
		default:
			f.Nested = omitFieldPath(f.Nested, rest)
		}
		out = append(out, f)
	}
	return out
}

func hasFieldPath(fields []Field, path string) bool {
	name, rest, nested := strings.Cut(path, ".")
	for _, f := range fields {
		if f.ProtoName != name {
			continue
		}
		return !nested || hasFieldPath(f.Nested, rest)
	}
	return false
}

// applyValues resolves a Values map onto the normalized fields. Values
// constrain a plain string a practitioner writes, and every alias must
// stand for an allowed value.
func applyValues(entity string, values map[string]Values, byName map[string]*Field) {

	for _, n := range sortedKeys(values) {
		v := values[n]
		f, ok := byName[n]
		switch {
		case !ok:
			panic(fmt.Sprintf("%s: Values references unknown field %q", entity, n))
		case f.Kind != FieldString:
			panic(fmt.Sprintf("%s.%s: Values apply only to a string field", entity, n))
		case f.Reference != nil:
			panic(fmt.Sprintf("%s.%s: a reference is validated by prefix; it takes no Values", entity, n))
		case len(v.Allowed) == 0:
			panic(fmt.Sprintf("%s.%s: Values needs at least one allowed value", entity, n))
		}
		for _, alias := range sortedKeys(v.Aliases) {
			if !slices.Contains(v.Allowed, v.Aliases[alias]) {
				panic(fmt.Sprintf("%s.%s: alias %q stands for %q, which is not an allowed value", entity, n, alias, v.Aliases[alias]))
			}
			if slices.Contains(v.Allowed, alias) {
				panic(fmt.Sprintf("%s.%s: alias %q is itself an allowed value", entity, n, alias))
			}
		}
		f.Values = &v
	}
}

// applyReferences resolves a References map onto the normalized fields. A
// reference must name a plain string field, one a practitioner writes, and
// say what it references.
func applyReferences(entity string, refs map[string]Reference, byName map[string]*Field) {

	for _, n := range sortedKeys(refs) {
		ref := refs[n]
		f, ok := byName[n]
		switch {
		case !ok:
			panic(fmt.Sprintf("%s: References references unknown field %q", entity, n))
		case f.Kind != FieldString:
			panic(fmt.Sprintf("%s.%s: a reference must be a string field", entity, n))
		case f.Computed:
			panic(fmt.Sprintf("%s.%s: a reference is an input; it cannot be computed", entity, n))
		}
		validateReference(fmt.Sprintf("%s.%s", entity, n), ref)
		f.Reference = &ref
	}
}

// validateReference panics on a Reference missing what its validator needs.
// An empty Prefix is a target whose ids carry none.
func validateReference(where string, ref Reference) {
	if ref.Target == "" {
		panic(fmt.Sprintf("%s: a Reference needs a Target", where))
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// normalizeField maps one field descriptor to its normalized form, binding
// the Go struct field along the way. allowNested admits a singular
// message-typed field as a typed nested attribute; it is false inside a
// nested message, which is what holds nesting to one level.
func normalizeField(t reflect.Type, fd protoreflect.FieldDescriptor, jsonSet map[string]bool, allowNested bool) Field {

	name := string(fd.Name())

	f := Field{
		ProtoName: name,
		GoName:    goFieldName(t, name),
	}
	f.GoType = mustStructField(t, f.GoName).Type

	if oneof := fd.ContainingOneof(); oneof != nil && !oneof.IsSynthetic() {
		panic(fmt.Sprintf("%s.%s: oneof fields are not yet supported", t.Name(), name))
	}

	f.Kind = fieldKind(t, fd, jsonSet[name], allowNested)

	if fd.HasOptionalKeyword() && fd.Kind() != protoreflect.MessageKind {
		if f.Kind != FieldBool && f.Kind != FieldInt64 {
			panic(fmt.Sprintf("%s.%s: proto3 optional %s fields are not yet supported (bool and integer only)", t.Name(), name, fd.Kind()))
		}
		f.Presence = true
	}

	if f.Kind == FieldEnum {
		f.EnumValues = enumValueNames(fd)
	}
	if f.Kind == FieldNestedMessage || f.Kind == FieldRepeatedMessage {
		f.Nested = normalizeNested(t, f, fd)
	}

	return f
}

// fieldKind classifies a field by cardinality first, then by type.
func fieldKind(t reflect.Type, fd protoreflect.FieldDescriptor, jsonMarked, allowNested bool) FieldKind {

	switch {
	case fd.IsMap():
		if fd.MapKey().Kind() != protoreflect.StringKind || fd.MapValue().Kind() != protoreflect.StringKind {
			panic(fmt.Sprintf("%s.%s: only map<string, string> fields are supported", t.Name(), fd.Name()))
		}
		return FieldStringMap
	case fd.IsList():
		switch fd.Kind() {
		case protoreflect.StringKind:
			return FieldStringList
		case protoreflect.MessageKind:
			return repeatedMessageKind(t.Name(), fd, jsonMarked, allowNested)
		default:
			panic(fmt.Sprintf("%s.%s: only repeated string and message fields are supported", t.Name(), fd.Name()))
		}
	default:
		return scalarKind(t.Name(), fd, jsonMarked, allowNested)
	}
}

// enumValueNames returns the proto enum value names in declaration order.
func enumValueNames(fd protoreflect.FieldDescriptor) []string {

	values := fd.Enum().Values()

	names := make([]string, 0, values.Len())
	for i := 0; i < values.Len(); i++ {
		names = append(names, string(values.Get(i).Name()))
	}

	return names
}

// normalizeNested normalizes the fields of a nested message attribute. The
// nested message takes no JSON markers and no further nesting: one level is
// the whole of the feature, and anything deeper stays on the protojson lane.
func normalizeNested(owner reflect.Type, f Field, fd protoreflect.FieldDescriptor) []Field {

	t := f.GoType
	if t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	fds := fd.Message().Fields()
	if fds.Len() == 0 {
		panic(fmt.Sprintf("%s.%s: nested message %s has no fields", owner.Name(), f.ProtoName, fd.Message().FullName()))
	}

	nested := make([]Field, 0, fds.Len())
	for i := 0; i < fds.Len(); i++ {
		nested = append(nested, normalizeField(t, fds.Get(i), nil, false))
	}

	return nested
}

// applyBehavior resolves the Resource marker's behavior lists onto the
// normalized fields.
func applyBehavior(entity string, res Resource, byName map[string]*Field) {

	for _, n := range res.Computed {
		byName[n].Computed = true
	}
	for _, n := range res.Volatile {
		byName[n].Computed = true
		byName[n].Volatile = true
	}
	for _, n := range res.Required {
		if byName[n].Computed {
			panic(fmt.Sprintf("%s.%s: field cannot be both required and computed", entity, n))
		}
		byName[n].Required = true
	}
	for _, n := range res.Immutable {
		byName[n].Immutable = true
	}
	for _, n := range res.Sensitive {
		byName[n].Sensitive = true
	}
	for _, n := range res.InputOnly {
		if byName[n].Computed {
			panic(fmt.Sprintf("%s.%s: field cannot be both input-only and computed; the server never returns an input-only field", entity, n))
		}
		byName[n].InputOnly = true
	}
	applyClearable(entity, res, byName)
}

// applyClearable marks the fields Resource.Clearable lists, after the
// behaviors they cannot be combined with are known.
func applyClearable(entity string, res Resource, byName map[string]*Field) {

	for _, n := range res.Clearable {
		f := byName[n]
		switch {
		case f.Required || f.Computed || f.InputOnly:
			panic(fmt.Sprintf("%s.%s: a clearable field is an optional input the server echoes; it cannot be required, computed, volatile or input-only", entity, n))
		case !clearableKinds[f.Kind]:
			panic(fmt.Sprintf("%s.%s: a clearable field is a string, timestamp, duration, bool, integer, string list or map, JSON document or nested message: its zero value must read as null, false or 0", entity, n))
		}
		f.Clearable = true
		// A nested message clears as a whole, and each child it carries
		// clears with it when the block stays but the child goes.
		for i := range f.Nested {
			if clearableChildKinds[f.Nested[i].Kind] {
				f.Nested[i].Clearable = true
			}
		}
	}
}

// clearableKinds are the kinds whose zero value reads back as null, or, for
// a plain bool or integer, as false or 0, which its default plans when the
// line is removed.
var clearableKinds = map[FieldKind]bool{
	FieldString:        true,
	FieldTimestamp:     true,
	FieldBool:          true,
	FieldStringList:    true,
	FieldStringMap:     true,
	FieldAny:           true,
	FieldStruct:        true,
	FieldJSONMessage:   true,
	FieldJSONList:      true,
	FieldNestedMessage: true,
	FieldDuration:      true,
	FieldInt64:         true,
}

// clearableChildKinds are the children of a clearable nested message that
// clear with it.
var clearableChildKinds = map[FieldKind]bool{
	FieldString:    true,
	FieldTimestamp: true,
	FieldBool:      true,
}

func scalarKind(entity string, fd protoreflect.FieldDescriptor, jsonMarked, allowNested bool) FieldKind {
	switch fd.Kind() {
	case protoreflect.StringKind:
		return FieldString
	case protoreflect.BoolKind:
		return FieldBool
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint32Kind, protoreflect.Fixed32Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return FieldInt64
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return FieldFloat64
	case protoreflect.EnumKind:
		return FieldEnum
	case protoreflect.MessageKind:
		return messageKind(entity, fd, jsonMarked, allowNested)
	default:
		panic(fmt.Sprintf("%s.%s: field kind %s is not yet supported", entity, fd.Name(), fd.Kind()))
	}
}

// messageKind classifies a message-typed field: the well-known types, the
// protojson lane for anything in the JSON list, and a typed nested
// attribute for the rest.
func messageKind(entity string, fd protoreflect.FieldDescriptor, jsonMarked, allowNested bool) FieldKind {
	switch fd.Message().FullName() {
	case "google.protobuf.Timestamp":
		return FieldTimestamp
	case "google.protobuf.Duration":
		return FieldDuration
	case "google.protobuf.Any":
		if !jsonMarked {
			panic(fmt.Sprintf("%s.%s: google.protobuf.Any fields must be declared in Resource.JSON", entity, fd.Name()))
		}
		return FieldAny
	case "google.protobuf.Struct":
		if !jsonMarked {
			panic(fmt.Sprintf("%s.%s: google.protobuf.Struct fields must be declared in Resource.JSON", entity, fd.Name()))
		}
		return FieldStruct
	}
	if jsonMarked {
		return FieldJSONMessage
	}
	if allowNested {
		return FieldNestedMessage
	}
	panic(fmt.Sprintf("%s.%s: message-typed field %s sits more than one level deep; typed nested attributes nest one level, so declare the outer field in the JSON list instead", entity, fd.Name(), fd.Message().FullName()))
}

// repeatedMessageKind classifies a repeated message field: a JSON array for
// anything in the JSON list, a list-nested attribute for the rest. A
// well-known type has no fields of its own to nest, so it takes the JSON
// lane.
func repeatedMessageKind(entity string, fd protoreflect.FieldDescriptor, jsonMarked, allowNested bool) FieldKind {

	if jsonMarked {
		return FieldJSONList
	}
	if fd.Message().FullName().Parent() == "google.protobuf" {
		panic(fmt.Sprintf("%s.%s: repeated %s is supported only on the JSON lane; declare it in the JSON list", entity, fd.Name(), fd.Message().FullName()))
	}
	if allowNested {
		return FieldRepeatedMessage
	}
	panic(fmt.Sprintf("%s.%s: repeated message field %s sits more than one level deep; typed nested attributes nest one level, so declare the outer field in the JSON list instead", entity, fd.Name(), fd.Message().FullName()))
}

// validateFieldNames panics when a behavior list references a proto field
// that does not exist, listing the valid names.
func (r Resource) validateFieldNames(entity string, fds protoreflect.FieldDescriptors) {

	valid := map[string]bool{}
	names := make([]string, 0, fds.Len())
	for i := 0; i < fds.Len(); i++ {
		n := string(fds.Get(i).Name())
		valid[n] = true
		names = append(names, n)
	}
	sort.Strings(names)

	check := func(list []string, label string) {
		for _, n := range list {
			if !valid[n] {
				panic(fmt.Sprintf("%s: %s references unknown field %q (fields: %s)", entity, label, n, strings.Join(names, ", ")))
			}
		}
	}

	check(r.Required, "Required")
	check(r.Immutable, "Immutable")
	check(r.Computed, "Computed")
	check(r.Sensitive, "Sensitive")
	check(r.InputOnly, "InputOnly")
	check(r.Clearable, "Clearable")
	check(r.Volatile, "Volatile")
	check(r.WriteOnly, "WriteOnly")
	check(r.JSON, "JSON")
}

// goFieldName resolves a proto field name to the Go struct field name by
// reading the protoc-gen-go struct tags, so no naming scheme is guessed.
func goFieldName(t reflect.Type, protoName string) string {

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("protobuf")
		if tag == "" {
			continue
		}
		for _, part := range strings.Split(tag, ",") {
			if part == "name="+protoName {
				return f.Name
			}
		}
	}

	panic(fmt.Sprintf("%s: no Go struct field found for proto field %q", t.Name(), protoName))
}

func mustStructField(t reflect.Type, goName string) reflect.StructField {
	f, ok := t.FieldByName(goName)
	if !ok {
		panic(fmt.Sprintf("%s: no struct field %q", t.Name(), goName))
	}
	return f
}
