package tracker

import "testing"

func TestCheckConfigRequiresRegistryKey(t *testing.T) {
	t.Setenv("REGISTRY_KEY", "")
	if CheckConfig() == nil {
		t.Error("started without REGISTRY_KEY: anyone could delete and block releases")
	}
	t.Setenv("REGISTRY_KEY", "k")
	if err := CheckConfig(); err != nil {
		t.Error(err)
	}
}
