package config

import (
	"fmt"
	"reflect"
	"slices"
)

// Change is a setting whose value differs between two configurations.
type Change struct {
	Name     string // Such as pools[linux].max_runners
	Old, New any
}

// Compare returns the settings that a running server can change to get from one
// configuration to another, and the names of the changed ones that need a restart. The
// tag reload:"true" marks the first kind, so a setting without it needs a restart. The
// order of pools and backends does not matter. Both configurations must be valid.
func Compare(from, to *Config) (changes []Change, restart []string) {
	c := &comparison{}
	c.structs("", reflect.ValueOf(*from), reflect.ValueOf(*to))
	return c.changes, c.restart
}

type comparison struct {
	changes []Change
	restart []string
}

// structs compares the settings of a section.
func (c *comparison) structs(section string, from, to reflect.Value) {
	for i := range from.NumField() {
		field := from.Type().Field(i)
		if !field.IsExported() {
			continue // Not a setting, and follows from others
		}
		name := section + field.Tag.Get("yaml")
		a, b := from.Field(i), to.Field(i)
		switch {
		case field.Type.Kind() == reflect.Struct:
			c.structs(name+".", a, b)
		case field.Type == reflect.TypeFor[[]PoolConfig]():
			compareNamed(c, name, withDefaults(a.Interface().([]PoolConfig)), withDefaults(b.Interface().([]PoolConfig)), func(p PoolConfig) string { return p.Name })
		case field.Type == reflect.TypeFor[[]BackendConfig]():
			compareNamed(c, name, a.Interface().([]BackendConfig), b.Interface().([]BackendConfig), func(b BackendConfig) string { return b.Name })
		case same(a, b):
		case field.Tag.Get("reload") == "true":
			c.changes = append(c.changes, Change{Name: name, Old: a.Interface(), New: b.Interface()})
		default:
			c.restart = append(c.restart, name)
		}
	}
}

// compareNamed compares the entries of a list that have the same name.
func compareNamed[T any](c *comparison, list string, from, to []T, nameOf func(T) string) {
	find := func(entries []T, name string) int {
		return slices.IndexFunc(entries, func(e T) bool { return nameOf(e) == name })
	}
	for _, entry := range from {
		name := fmt.Sprintf("%s[%s]", list, nameOf(entry))
		if i := find(to, nameOf(entry)); i >= 0 {
			c.structs(name+".", reflect.ValueOf(entry), reflect.ValueOf(to[i]))
		} else {
			c.restart = append(c.restart, name)
		}
	}
	for _, entry := range to {
		if find(from, nameOf(entry)) < 0 {
			c.restart = append(c.restart, fmt.Sprintf("%s[%s]", list, nameOf(entry)))
		}
	}
}

// same reports whether two values of a setting mean the same. An empty list is like none.
func same(a, b reflect.Value) bool {
	switch a.Kind() {
	case reflect.Slice, reflect.Map:
		if a.Len() == 0 && b.Len() == 0 {
			return true
		}
	}
	return reflect.DeepEqual(a.Interface(), b.Interface())
}

// withDefaults returns copies of pools in which a missing enabled is written out.
func withDefaults(pools []PoolConfig) []PoolConfig {
	pools = slices.Clone(pools)
	for i := range pools {
		pools[i].Enabled = new(pools[i].IsEnabled())
	}
	return pools
}
