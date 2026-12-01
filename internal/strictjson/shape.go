package strictjson

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"time"
)

// DecodeExact checks field spelling, duplicate keys and every nested object.
func DecodeExact(raw []byte, target any) error {
	typeOf := reflect.TypeOf(target)
	if typeOf == nil || typeOf.Kind() != reflect.Pointer || checkShape(raw, typeOf.Elem(), 0) != nil {
		return ErrObject
	}
	if json.Unmarshal(raw, target) != nil {
		return ErrObject
	}
	return nil
}

var timeType = reflect.TypeFor[time.Time]()
var rawType = reflect.TypeFor[json.RawMessage]()

func checkShape(raw []byte, typ reflect.Type, depth int) error {
	if depth > 32 || !json.Valid(raw) {
		return ErrObject
	}
	if typ == timeType || typ == rawType {
		return nil
	}
	if typ.Kind() == reflect.Pointer {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil
		}
		return checkShape(raw, typ.Elem(), depth+1)
	}
	switch typ.Kind() {
	case reflect.Struct:
		return checkStruct(raw, typ, depth)
	case reflect.Slice, reflect.Array:
		return checkArray(raw, typ.Elem(), depth)
	case reflect.Interface:
		return nil
	default:
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return ErrObject
		}
		return nil
	}
}

func checkStruct(raw []byte, typ reflect.Type, depth int) error {
	names := make([]string, 0, typ.NumField())
	types := make(map[string]reflect.Type, typ.NumField())
	for index := 0; index < typ.NumField(); index++ {
		field := typ.Field(index)
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if !field.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		names = append(names, name)
		types[name] = field.Type
	}
	fields, err := Object(raw, names...)
	if err != nil {
		return ErrObject
	}
	for name, field := range fields {
		if checkShape(field, types[name], depth+1) != nil {
			return ErrObject
		}
	}
	return nil
}

func checkArray(raw []byte, typ reflect.Type, depth int) error {
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil || len(values) > 1024 {
		return ErrObject
	}
	for _, value := range values {
		if checkShape(value, typ, depth+1) != nil {
			return ErrObject
		}
	}
	return nil
}
