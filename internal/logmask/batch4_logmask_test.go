package logmask

import "testing"

func TestBatch4SkipsShortAndBooleanEnvValues(t *testing.T) {
	m := New("echo build", []string{"NO_PASS=1", "SKIP_TOKEN=true", "SHORT_PWD=abc", "REAL_PASSWORD=mySecretValue99"}, nil)
	got := m.Text("step 1: true abc mySecretValue99")
	if got != "step 1: true abc ******" {
		t.Fatalf("短值/布尔值不应破坏构建日志：%q", got)
	}
}
