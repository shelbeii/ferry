package build

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/captain/ferry/internal/config"
)

func TestPlanGroupsAndEach(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ferry.yaml")
	os.WriteFile(p, []byte(`
version: 1
project: demo
builds:
  maven: {command: "mvn -pl ${each:module} -am package -P${profile}", lock: maven}
targets:
  prod: {host: h, runAs: u, vars: {profile: prod}}
apps:
  - {name: A, type: java, build: maven, vars: {module: m/a}, artifact: {path: a.jar}}
  - {name: B, type: java, build: maven, vars: {module: m/b}, artifact: {path: b.jar}}
  - {name: C, type: java, build: {command: "echo ${app} ${module}", workdir: sub}, vars: {module: c}, artifact: {path: c.jar}}
  - {name: D, type: java, artifact: {path: d.jar}}
`), 0o644)
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	f, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	tg, _ := f.Target("prod")
	apps, _ := f.Select(tg, nil)
	steps, err := Plan(f, tg, apps)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("应合并为 2 步：%d", len(steps))
	}
	if steps[0].Command != "mvn -pl m/a,m/b -am package -Pprod" || steps[0].Lock != "maven" || len(steps[0].Apps) != 2 {
		t.Fatalf("%+v", steps[0])
	}
	if steps[1].Command != "echo C c" || steps[1].Workdir != filepath.Join(dir, "sub") || !strings.HasPrefix(steps[1].Lock, "dir-") {
		t.Fatalf("%+v", steps[1])
	}
}

func TestRunCapturesFailure(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{LogDir: filepath.Join(dir, "logs"), LockDir: filepath.Join(dir, "locks")}
	if _, err := r.Run(&Step{Name: "ok", Command: "echo hello", Workdir: dir, Lock: "x"}); err != nil {
		t.Fatal(err)
	}
	_, err := r.Run(&Step{Name: "bad", Command: "echo boom && exit 3", Workdir: dir, Lock: "x"})
	be, ok := err.(*Error)
	if !ok || len(be.Tail) == 0 || !strings.Contains(be.Tail[len(be.Tail)-1], "boom") {
		t.Fatalf("%v", err)
	}
}

func TestRunOmitsAppSecretEnvironment(t *testing.T) {
	const name = "FERRY_SECRET_API_DB_PASSWORD"
	t.Setenv(name, "dummy-do-not-print")
	dir := t.TempDir()
	var out bytes.Buffer
	command := "test -z \"${" + name + "+x}\" && echo passed"
	if runtime.GOOS == "windows" {
		command = "if defined " + name + " (exit /b 1) else (echo passed)"
	}
	r := &Runner{Out: &out, OmitEnv: []string{name}, LogDir: filepath.Join(dir, "logs"), LockDir: filepath.Join(dir, "locks")}
	if _, err := r.Run(&Step{Name: "build", Command: command, Workdir: dir, Lock: "build"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "passed") {
		t.Fatal("build did not confirm the secret was absent")
	}
}

func TestRunOmitsCredentialEnvironmentPrefixes(t *testing.T) {
	const name = "FERRY_SUDO_PASSWORD_PROD"
	t.Setenv(name, "synthetic-build-test-value")
	dir := t.TempDir()
	var out bytes.Buffer
	command := "test -z \"${" + name + "+x}\" && echo passed"
	if runtime.GOOS == "windows" {
		command = "if defined " + name + " (exit /b 1) else (echo passed)"
	}
	r := &Runner{Out: &out, OmitEnvPrefixes: []string{"FERRY_SUDO_"}, LogDir: filepath.Join(dir, "logs"), LockDir: filepath.Join(dir, "locks")}
	if _, err := r.Run(&Step{Name: "build", Command: command, Workdir: dir, Lock: "build"}); err != nil || !strings.Contains(out.String(), "passed") {
		t.Fatalf("build inherited a credential: %v", err)
	}
}

func TestPlanRejectsBadWorkdir(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ferry.yaml")
	write := func(workdir string) error {
		os.WriteFile(p, []byte(`
version: 1
project: demo
targets: {prod: {host: h, runAs: u}}
apps:
  - {name: A, type: java, build: {command: mvn package, workdir: "`+workdir+`"}, artifact: {path: a.jar}}
`), 0o644)
		f, err := config.Load(p)
		if err != nil {
			t.Fatal(err)
		}
		tg, _ := f.Target("prod")
		apps, _ := f.Select(tg, nil)
		_, err = Plan(f, tg, apps)
		return err
	}
	if err := write("no-such-dir"); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("不存在的目录应报错：%v", err)
	}
	root := filepath.VolumeName(dir) + string(filepath.Separator)
	if err := write(filepath.ToSlash(root)); err == nil || !strings.Contains(err.Error(), "磁盘根目录") {
		t.Fatalf("磁盘根目录应报错：%v", err)
	}
}

func TestNormalizeWrapperCommand(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"mvnw", "mvnw.cmd", "gradlew", "gradlew.bat"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("echo ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, cmd, shell, goos, want string
	}{
		{"posix bare mvnw", "mvnw clean package -DskipTests", "", "linux", "./mvnw clean package -DskipTests"},
		{"posix win cmd syntax", `.\mvnw.cmd -pl api -am package`, "", "darwin", "./mvnw -pl api -am package"},
		{"posix env prefix", "JAVA_HOME=/jdk mvnw package", "", "linux", "JAVA_HOME=/jdk ./mvnw package"},
		{"posix chained gradlew", "echo start && gradlew bootJar -x test", "", "linux", "echo start && ./gradlew bootJar -x test"},
		{"posix arg untouched", `echo "mvnw" && echo mvnw`, "", "linux", `echo "mvnw" && echo mvnw`},
		{"windows bare mvnw", "mvnw clean package", "", "windows", "mvnw.cmd clean package"},
		{"windows posix syntax", "./gradlew :api:bootJar -x test", "", "windows", "gradlew.bat :api:bootJar -x test"},
		{"windows bash explicit", "mvnw clean package", "bash", "windows", "./mvnw clean package"},
		{"windows pwsh", "./mvnw clean package", "pwsh", "windows", `.\mvnw.cmd clean package`},
		{"no wrapper keeps original", "mvn clean package", "", "linux", "mvn clean package"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeWrapperCommand(tc.cmd, dir, tc.shell, tc.goos); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	emptyDir := t.TempDir()
	if got := normalizeWrapperCommand("mvnw clean", emptyDir, "", "linux"); got != "mvnw clean" {
		t.Fatalf("目录里没有 wrapper 时不应改写：%q", got)
	}
}
