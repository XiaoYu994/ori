package console_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"ori/internal/audit"
	"ori/internal/console"
	"ori/internal/events"
	"ori/internal/safehttp"
	"ori/internal/webhook"
)

type contractWebhookStore struct{}

func (contractWebhookStore) ListWebhooks(context.Context, int64) ([]webhook.Subscription, error) {
	return nil, nil
}
func (contractWebhookStore) CreateWebhook(context.Context, webhook.CreateParams) (webhook.Subscription, error) {
	return webhook.Subscription{}, nil
}
func (contractWebhookStore) UpdateWebhook(context.Context, webhook.UpdateParams) (webhook.Subscription, error) {
	return webhook.Subscription{}, nil
}
func (contractWebhookStore) DeleteWebhook(context.Context, int64, int64) error { return nil }
func (contractWebhookStore) RotateWebhookSecret(context.Context, int64, int64, []byte, string) (webhook.Subscription, error) {
	return webhook.Subscription{}, nil
}
func (contractWebhookStore) EnqueueWebhookTest(context.Context, int64, int64) (webhook.TestEnqueueResult, error) {
	return webhook.TestEnqueueResult{}, nil
}
func (contractWebhookStore) ListWebhookDeliveries(context.Context, webhook.DeliveryListOptions) ([]webhook.Delivery, error) {
	return nil, nil
}

func newContractWebhookCipher(t *testing.T) *webhook.SecretCipher {
	t.Helper()
	key, err := webhook.ParseMasterKeyHex(strings.Repeat("12", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	c, err := webhook.NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	return c
}

func TestOpenAPISpecVersionAndErrorCodeSync(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	if ver, _ := doc["openapi"].(string); ver != "3.1.0" {
		t.Fatalf("openapi version = %q, want 3.1.0", ver)
	}

	components := console.AsMapForTest(t, doc["components"], "components")
	schemas := console.AsMapForTest(t, components["schemas"], "components.schemas")
	specCodes := readSchemaEnumStrings(t, schemas, "ErrorCode")
	slices.Sort(specCodes)

	whMod := webhook.NewConsoleModule(contractWebhookStore{}, newContractWebhookCipher(t), safehttp.URLValidationOptions{})
	ep, ok := whMod.(console.ErrorCodeProvider)
	if !ok {
		t.Fatal("webhook console module must implement console.ErrorCodeProvider")
	}

	var combined []string
	combined = append(combined, console.AllErrorCodes()...)
	combined = append(combined, ep.ErrorCodes()...)
	seen := make(map[string]struct{}, len(combined))
	for _, code := range combined {
		if _, dup := seen[code]; dup {
			t.Fatalf("duplicate error code %q across console and modules", code)
		}
		seen[code] = struct{}{}
	}
	slices.Sort(combined)

	if !slices.Equal(specCodes, combined) {
		t.Fatalf("ErrorCode enum drift between api/openapi.yaml and Go code:\nopenapi(%d)=%v\ngo(%d)=%v",
			len(specCodes), specCodes, len(combined), combined)
	}

	targetTypes := audit.AllTargetTypes()
	wantTargets := make([]string, 0, len(targetTypes))
	for _, tt := range targetTypes {
		wantTargets = append(wantTargets, string(tt))
	}
	slices.Sort(wantTargets)
	specTargets := readSchemaEnumStrings(t, schemas, "AuditTargetType")
	slices.Sort(specTargets)
	if !slices.Equal(specTargets, wantTargets) {
		t.Fatalf("AuditTargetType enum drift:\nopenapi=%v\naudit=%v", specTargets, wantTargets)
	}

	metaKeys := audit.AllMetaFilterKeys()
	wantMetaKeys := make([]string, 0, len(metaKeys))
	for _, mk := range metaKeys {
		wantMetaKeys = append(wantMetaKeys, string(mk))
	}
	slices.Sort(wantMetaKeys)
	specMetaKeys := readSchemaEnumStrings(t, schemas, "AuditMetaFilterKey")
	slices.Sort(specMetaKeys)
	if !slices.Equal(specMetaKeys, wantMetaKeys) {
		t.Fatalf("AuditMetaFilterKey enum drift:\nopenapi=%v\naudit=%v", specMetaKeys, wantMetaKeys)
	}

	sseEventTypes := events.AllEventTypes()
	wantEventTypes := make([]string, 0, len(sseEventTypes))
	for _, et := range sseEventTypes {
		wantEventTypes = append(wantEventTypes, string(et))
	}
	slices.Sort(wantEventTypes)
	specEventTypes := readSchemaEnumStrings(t, schemas, "SSEEventType")
	slices.Sort(specEventTypes)
	if !slices.Equal(specEventTypes, wantEventTypes) {
		t.Fatalf("SSEEventType enum drift:\nopenapi=%v\nevents=%v", specEventTypes, wantEventTypes)
	}

	sseResourceTypes := events.AllResourceTypes()
	wantResourceTypes := make([]string, 0, len(sseResourceTypes))
	for _, rt := range sseResourceTypes {
		wantResourceTypes = append(wantResourceTypes, string(rt))
	}
	slices.Sort(wantResourceTypes)
	specResourceTypes := readSchemaEnumStrings(t, schemas, "SSEResourceType")
	slices.Sort(specResourceTypes)
	if !slices.Equal(specResourceTypes, wantResourceTypes) {
		t.Fatalf("SSEResourceType enum drift:\nopenapi=%v\nevents=%v", specResourceTypes, wantResourceTypes)
	}
}

func readSchemaEnumStrings(t *testing.T, schemas map[string]any, name string) []string {
	t.Helper()
	s := console.AsMapForTest(t, schemas[name], "components.schemas."+name)
	enumRaw := console.AsSliceForTest(t, s["enum"], "components.schemas."+name+".enum")
	out := make([]string, 0, len(enumRaw))
	for i, item := range enumRaw {
		str, ok := item.(string)
		if !ok || str == "" {
			t.Fatalf("%s.enum[%d] = %#v, want non-empty string", name, i, item)
		}
		out = append(out, str)
	}
	return out
}

func TestOpenAPIRoutesCoverAllRegisteredConsoleRoutes(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	pathsMap := console.AsMapForTest(t, doc["paths"], "paths")

	cipher := newContractWebhookCipher(t)
	mux := console.NewFullContractMuxForTest(t,
		webhook.NewConsoleModule(contractWebhookStore{}, cipher, safehttp.URLValidationOptions{}),
	)

	// 1. 正向校验：api/openapi.yaml 中每个 /api/v1/* 操作都能在完全装配的 console mux 匹配到精确路由模式。
	oaRoutes := make(map[string]struct{})
	for routePath, pathItemAny := range pathsMap {
		if !strings.HasPrefix(routePath, console.APIV1Prefix) {
			continue
		}
		pathItem := console.AsMapForTest(t, pathItemAny, "paths."+routePath)
		concretePath := routePath
		concretePath = strings.ReplaceAll(concretePath, "{code}", "AbC123xy")
		concretePath = strings.ReplaceAll(concretePath, "{id}", "1")
		concretePath = strings.ReplaceAll(concretePath, "{user_id}", "2")

		for _, method := range []string{"get", "post", "patch", "delete"} {
			if _, hasOp := pathItem[method]; !hasOp {
				continue
			}
			upperMethod := strings.ToUpper(method)
			wantPattern := upperMethod + " " + routePath
			oaRoutes[wantPattern] = struct{}{}

			req := httptest.NewRequest(upperMethod, concretePath, nil)
			_, gotPattern := mux.Handler(req)
			if gotPattern != wantPattern {
				t.Errorf("openapi operation %q resolved on ServeMux to %q, want %q", wantPattern, gotPattern, wantPattern)
			}
		}
	}

	// 2. 反向守门：扫描 internal/console 与已垂直拆出的模块源码中的 Handle("METHOD ...") 声明，防止新增路由漏写 api/openapi.yaml。
	staticRoutes := collectStaticConsoleRoutes(t, ".", "../webhook")
	for _, pat := range staticRoutes {
		if _, ok := oaRoutes[pat]; !ok {
			t.Errorf("registered console route %q is missing from api/openapi.yaml", pat)
		}
	}
}

func collectStaticConsoleRoutes(t *testing.T, dirs ...string) []string {
	t.Helper()
	reHandle := regexp.MustCompile(`Handle\("((?:GET|POST|PATCH|DELETE))\s+"\s*\+\s*(?:console\.)?([A-Za-z0-9_]+)(?:\s*\+\s*"([^"]*)")?`)
	constMap := map[string]string{
		"APIV1Prefix":      console.APIV1Prefix,
		"capabilitiesPath": console.APIV1Prefix + "/capabilities",
		"authLogoutPath":   console.APIV1Prefix + "/auth/logout",
		"mePath":           console.APIV1Prefix + "/me",
		"eventsPath":       console.APIV1Prefix + "/events",
	}

	var out []string
	for _, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatalf("glob go files in %s: %v", dir, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatalf("read %s: %v", f, err)
			}
			for _, m := range reHandle.FindAllStringSubmatch(string(raw), -1) {
				method, sym, suffix := m[1], m[2], m[3]
				prefix, ok := constMap[sym]
				if !ok {
					continue
				}
				out = append(out, method+" "+prefix+suffix)
			}
		}
	}
	return out
}
