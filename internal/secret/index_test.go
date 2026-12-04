package secret

import "testing"

func TestDescribeAppSecretKindAndTargetEnv(t *testing.T) {
	kind, label := describe(AppAccount("shop", "prod", "api", "DB_PASSWORD"))
	if kind != KindApp || label != "shop/prod/api/DB_PASSWORD" {
		t.Fatalf("AppAccount 归类错误：kind=%q label=%q", kind, label)
	}
	kind2, label2 := describe(AppAgeIdentityAccount)
	if kind2 != KindApp || label2 == "" {
		t.Fatalf("AppAgeIdentityAccount 归类错误：kind=%q label=%q", kind2, label2)
	}
	if got := TargetAppEnv("prod-a", "shop-api", "DB_PASS"); got != "FERRY_SECRET_PROD_A_SHOP_API_DB_PASS" {
		t.Fatalf("TargetAppEnv 格式错误：%q", got)
	}
}
