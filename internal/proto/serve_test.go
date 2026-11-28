package proto

import "testing"

func TestServeEligibleAndHeavy(t *testing.T) {
	cases := []struct {
		name     string
		cmd      string
		req      *Request
		eligible bool
		heavy    bool
	}{
		// 纯只读轻命令
		{"status", "status", &Request{}, true, false},
		{"history", "history", &Request{}, true, false},
		{"logtail", "logtail", &Request{}, true, false},
		{"swlogs", "swlogs", &Request{}, true, false},
		{"logread-tail", "logread", &Request{}, true, false},
		{"logread-offset", "logread", &Request{Around: 100, AroundOffset: 4096}, true, false},
		{"logread-around-line", "logread", &Request{Around: 100}, true, true},
		{"runtimecheck", "runtimecheck", &Request{}, true, false},

		// 纯只读重命令
		{"software", "software", &Request{}, true, true},
		{"ports", "ports", &Request{}, true, true},
		{"portcheck", "portcheck", &Request{}, true, true},
		{"appruntimes", "appruntimes", &Request{}, true, true},
		{"who", "who", &Request{}, true, true},
		{"swcheck", "swcheck", &Request{}, true, true},
		{"swresolve", "swresolve", &Request{}, true, true},
		{"repoprobe", "repoprobe", &Request{}, true, true},

		// 混合命令：audit
		{"audit-query", "audit", &Request{AuditQuery: &AuditQuery{Limit: 100}}, true, false},
		{"audit-write", "audit", &Request{Audit: &AuditEntry{Kind: "file-save"}}, false, false},

		// 混合命令：swconfig
		{"swconfig-list", "swconfig", &Request{SoftwareConfig: &SoftwareConfigRequest{Operation: "list"}}, true, false},
		{"swconfig-read", "swconfig", &Request{SoftwareConfig: &SoftwareConfigRequest{Operation: "read"}}, true, false},
		{"swconfig-save", "swconfig", &Request{SoftwareConfig: &SoftwareConfigRequest{Operation: "save"}}, false, false},
		{"swconfig-restore", "swconfig", &Request{SoftwareConfig: &SoftwareConfigRequest{Operation: "restore"}}, false, false},
		{"swconfig-associate", "swconfig", &Request{SoftwareConfig: &SoftwareConfigRequest{Operation: "associate"}}, false, false},

		// 混合命令：backup
		{"backup-status", "backup", &Request{Backup: &BackupSpec{Action: "status"}}, true, false},
		{"backup-empty-status", "backup", &Request{Backup: &BackupSpec{}}, true, false},
		{"backup-list", "backup", &Request{Backup: &BackupSpec{Action: "list"}}, true, false},
		{"backup-run", "backup", &Request{Backup: &BackupSpec{Action: "run"}}, false, false},
		{"backup-on", "backup", &Request{Backup: &BackupSpec{Action: "on"}}, false, false},
		{"backup-restore", "backup", &Request{Backup: &BackupSpec{Action: "restore"}}, false, false},

		// 混合命令：monitor
		{"monitor-status", "monitor", &Request{Monitor: &MonitorSpec{Action: "status"}}, true, false},
		{"monitor-check", "monitor", &Request{Monitor: &MonitorSpec{Action: "check"}}, true, true},
		{"monitor-on", "monitor", &Request{Monitor: &MonitorSpec{Action: "on"}}, false, false},
		{"monitor-test", "monitor", &Request{Monitor: &MonitorSpec{Action: "test"}}, false, false},

		// 混合命令：swunit / swservice / preflight
		{"swunit-logs", "swunit", &Request{Action: "logs", SwUnit: "nginx.service"}, true, false},
		{"swunit-restart", "swunit", &Request{Action: "restart", SwUnit: "nginx.service"}, false, false},
		{"swservice-get", "swservice", &Request{Action: "get", Instance: "redis"}, true, false},
		{"swservice-default-get", "swservice", &Request{Instance: "redis"}, true, false},
		{"swservice-set", "swservice", &Request{Action: "set", Instance: "redis"}, false, false},
		{"preflight-plan", "preflight", &Request{FixPerms: "plan"}, true, true},
		{"preflight-apply", "preflight", &Request{FixPerms: "apply"}, false, true},

		// 改动服务器的命令一律不可走常驻
		{"deploy", "deploy", &Request{}, false, false},
		{"control", "control", &Request{Action: "restart"}, false, false},
		{"portset", "portset", &Request{Action: "open", Port: 80}, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ServeEligible(tc.cmd, tc.req); got != tc.eligible {
				t.Errorf("ServeEligible(%q) = %v, want %v", tc.cmd, got, tc.eligible)
			}
			if tc.eligible {
				if got := IsServeHeavy(tc.cmd, tc.req); got != tc.heavy {
					t.Errorf("IsServeHeavy(%q) = %v, want %v", tc.cmd, got, tc.heavy)
				}
			}
		})
	}
}
