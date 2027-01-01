package magitrickle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"magitrickle/constant"
)

func TestNewAppWithoutSettingsHasDefaults(t *testing.T) {
	if _, err := os.Stat(cfgFileLocation); !errors.Is(err, os.ErrNotExist) {
		t.Skip("this machine has settings of its own")
	}
	a := New()
	if got := a.Config(); !reflect.DeepEqual(got, constant.DefaultAppConfig) {
		t.Errorf("unexpected settings: %+v", got)
	}
	if a.groupRevision == "" || a.subscriptionRevision == "" || cap(a.firewallRebuilt) != 1 {
		t.Error("the lists have no revision, or a firewall rebuild cannot be reported")
	}
}

// A setting that is missing in applyAppConfig or saveConfigLocked would be lost
// by the next save.
func TestEverySettingIsSavedAndLoaded(t *testing.T) {
	// Other settings have values of their own, but a switch has only two. So each
	// round turns one of them, or it could be mistaken for another.
	for turned, switches := 0, 1; turned < switches; turned++ {
		settings := constant.DefaultAppConfig
		n := 0
		switches = 0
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
				v.SetBool(v.Bool() != (switches == turned))
				switches++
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
			t.Errorf("saved %+v\nloaded %+v", settings, got)
		}
	}
}
