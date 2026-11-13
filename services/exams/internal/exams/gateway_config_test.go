package exams

import (
	"strings"
	"testing"
)

func gatewayConfigEnvironment(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{"MYSQL_HOST": "127.0.0.1", "MYSQL_PORT": "13306", "MYSQL_DATABASE": "cpm_dev", "MYSQL_USER": "synthetic", "MYSQL_PASSWORD": "synthetic", "AUTH_INTERNAL_KEY": strings.Repeat("s", 32), "EXAMS_AUTH_URL": "http://127.0.0.1:8002", "EXAMS_CORE_URL": "http://127.0.0.1:8003", "RABBITMQ_URL": "", "AUTH_OPERATIONS_EXAMS_KEY": strings.Repeat("o", 32), "EXAMS_OPERATIONS_DELIVERY_KEY": strings.Repeat("d", 32), "BFF_TESTS_CONTEXT_KEY": strings.Repeat("t", 32), "BFF_HOMEWORK_CONTEXT_KEY": strings.Repeat("h", 32), "BFF_ATTENDANCE_CONTEXT_KEY": strings.Repeat("a", 32), "EXAMS_SERVICE_KEY": strings.Repeat("e", 32), "BFF_EXAMS_CONTEXT_KEY": "", "EXAMS_NEW_STORAGE": ""} {
		t.Setenv(key, value)
	}
}
func TestExamsGatewayConfigurationIndependentOrDisabled(t *testing.T) {
	gatewayConfigEnvironment(t)
	for _, tc := range []struct {
		key string
		ok  bool
	}{{"", true}, {"short", false}, {strings.Repeat("s", 32), false}, {strings.Repeat("o", 32), false}, {strings.Repeat("d", 32), false}, {strings.Repeat("t", 32), false}, {strings.Repeat("h", 32), false}, {strings.Repeat("a", 32), false}, {strings.Repeat("e", 32), false}, {gatewayTestKey, true}} {
		t.Setenv("BFF_EXAMS_CONTEXT_KEY", tc.key)
		c, err := LoadConfig()
		if (err == nil) != tc.ok || err == nil && c.GatewayKey != tc.key {
			t.Fatal("gateway credential validation", err)
		}
	}
}
func TestNewExamStorageRequiresExplicitMode(t *testing.T) {
	gatewayConfigEnvironment(t)
	for _, tc := range []struct {
		mode      string
		v2, valid bool
	}{{"", false, true}, {"legacy", false, true}, {"v2", true, true}, {"true", false, false}, {"V2", false, false}, {" v2", false, false}} {
		t.Setenv("EXAMS_NEW_STORAGE", tc.mode)
		c, err := LoadConfig()
		if (err == nil) != tc.valid || err == nil && c.NewExamStorageV2 != tc.v2 {
			t.Fatalf("mode %q: %+v %v", tc.mode, c.NewExamStorageV2, err)
		}
	}
}
