package magitrickle

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"magitrickle/constant"
)

// A setting that is missing in applyAppConfig or saveConfigLocked would be lost
// by the next save.
func TestEverySettingIsSavedAndLoaded(t *testing.T) {
	settings := constant.DefaultAppConfig
	n := 0
	var fill func(reflect.Value)
	fill = func(v reflect.Value) {
		n++
		switch v.Kind() {
		case reflect.Struct:
			for i := range v.NumField() {
				fill(v.Field(i))
			}
		case reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			fill(v.Index(0))
		case reflect.String:
			v.SetString(fmt.Sprintf("value%d", n))
		case reflect.Bool:
			// A default would be read back even if the setting were not saved.
			v.SetBool(!v.Bool())
		case reflect.Int64:
			v.SetInt(int64(n) * int64(time.Second))
		default:
			v.SetUint(uint64(n))
		}
	}
	fill(reflect.ValueOf(&settings).Elem())
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := (&App{config: settings}).saveConfig(filename); err != nil {
		t.Fatal(err)
	}
	loaded := &App{config: constant.DefaultAppConfig}
	if err := loaded.loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	if got := loaded.Config(); !reflect.DeepEqual(got, settings) {
		t.Fatalf("saved %+v\nloaded %+v", settings, got)
	}
}
