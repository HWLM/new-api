package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeminiActionURL(t *testing.T) {
	for _, tc := range []struct {
		model, action, want string
	}{
		{"gemini-4-hydrogen", "countTokens?alt=sse", "countTokens"},
		{"gemini-embedding-001", "countTokens", "countTokens"},
		{"imagen-3", "countTokens", "countTokens"},
		{"gemini-4-hydrogen", "generateContent?tag=:countTokens", "generateContent"},
		{"gemini-4-hydrogen", "streamGenerateContent", "streamGenerateContent?alt=sse"},
		{"gemini-embedding-001", "embedContent", "embedContent"},
		{"imagen-3", "predict", "predict"},
	} {
		t.Run(tc.model+":"+tc.action, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/alias:"+tc.action, nil)
			c.Set("original_model", "alias")
			c.Set("model_mapping", `{"alias":"`+tc.model+`"}`)
			info := relaycommon.GenRelayInfoGemini(c, nil)
			info.InitChannelMeta(c)
			info.ChannelBaseUrl = "https://example.test"
			info.IsStream = strings.HasPrefix(tc.action, "stream") || c.Query("alt") == "sse"
			require.NoError(t, helper.ModelMappedHelper(c, info, nil))
			u, err := relay.GetAdaptor(constant.APITypeGemini).GetRequestURL(info)
			require.NoError(t, err)
			assert.Equal(t, "https://example.test/v1beta/models/"+tc.model+":"+tc.want, u)
		})
	}
}

func TestVertexCountTokensURL(t *testing.T) {
	info := &relaycommon.RelayInfo{
		RelayMode:   relayconstant.RelayModeGeminiCountTokens,
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-4-hydrogen", ApiVersion: "us-central1", ApiKey: `{"project_id":"test-project"}`},
	}
	a := relay.GetAdaptor(constant.APITypeVertexAi)
	a.Init(info)
	u, err := a.GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "https://us-central1-aiplatform.googleapis.com/v1/projects/test-project/locations/us-central1/publishers/google/models/gemini-4-hydrogen:countTokens", u)
	for _, name := range []string{"claude-3-5-sonnet", "llama-3"} {
		info.UpstreamModelName = name
		a.Init(info)
		_, err = a.GetRequestURL(info)
		require.Error(t, err, "non-Gemini models must not fall back to inference")
	}
}

func TestGeminiCountTokensRelay(t *testing.T) {
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldCache, oldRedis, oldRetries := common.MemoryCacheEnabled, common.RedisEnabled, common.RetryTimes
	oldConsume, oldError := common.LogConsumeEnabled, constant.ErrorLogEnabled
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMain, oldLog)
		common.MemoryCacheEnabled, common.RedisEnabled, common.RetryTimes = oldCache, oldRedis, oldRetries
		common.LogConsumeEnabled, constant.ErrorLogEnabled = oldConsume, oldError
	})
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.Log{}))
	common.MemoryCacheEnabled = false
	common.LogConsumeEnabled, constant.ErrorLogEnabled = true, true
	service.InitHttpClient()
	const alias = "unpriced-count-alias"
	require.False(t, helper.HasModelBillingConfig(alias))
	user := model.User{Username: "count-test", Quota: 1000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Name: "count", Key: "local-test", RemainQuota: 500, ExpiredTime: -1}
	require.NoError(t, db.Create(&token).Error)
	checkQuota := func() {
		var u model.User
		var tok model.Token
		if assert.NoError(t, db.First(&u, user.Id).Error) && assert.NoError(t, db.First(&tok, token.Id).Error) {
			assert.Equal(t, 1000, u.Quota)
			assert.Zero(t, u.UsedQuota)
			assert.Zero(t, u.RequestCount)
			assert.Equal(t, 500, tok.RemainQuota)
			assert.Zero(t, tok.UsedQuota)
		}
	}
	const contents = " {\n  \"contents\": [{\"parts\":[{\"text\":\"Hi\"}]}], \"extra\": false }\n"
	const nested = `{"generateContentRequest":{"model":"models/alias","contents":[{"parts":[{"text":"Hi"}]}]}}`
	const result = "{\"totalTokens\": 4}\n"
	const geminiPath = "/v1beta/models/gemini-4-hydrogen:countTokens"
	for _, tc := range []struct {
		name           string
		kind           int
		path, body     string
		status         int
		mime, response string
		retry          bool
	}{
		{"Gemini", constant.ChannelTypeGemini, geminiPath, contents, 200, "application/json; charset=utf-8", result, false},
		{"Vertex", constant.ChannelTypeVertexAi, "/v1/publishers/google/models/gemini-4-hydrogen:countTokens", contents, 200, "application/json", result, false},
		{"Sub2API", constant.ChannelTypeSub2API, geminiPath, nested, 200, "application/json", result, false},
		{"NewAPI", constant.ChannelTypeNewAPI, geminiPath, nested, 200, "application/json", result, false},
		{"invalid", constant.ChannelTypeGemini, geminiPath, nested, 400, "application/problem+json", `{"error":{"code":400,"message":"invalid"}}`, false},
		{"unavailable", constant.ChannelTypeGemini, geminiPath, contents, 503, "text/plain; charset=utf-8", "busy\n", false},
		{"no channel left", constant.ChannelTypeGemini, geminiPath, nested, 503, "application/json", `{"error":{"message":"busy"}}`, true},
		{"retry", constant.ChannelTypeGemini, geminiPath, nested, 200, "application/json", result, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			common.RetryTimes = 0
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				checkQuota() // a pre-debit followed by a refund would fail here
				data, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, tc.path, r.URL.Path)
				assert.Equal(t, tc.body, string(data))
				assert.Equal(t, int64(len(tc.body)), r.ContentLength)
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				assert.Equal(t, "count", r.Header.Get("X-Override"))
				if tc.kind == constant.ChannelTypeVertexAi {
					assert.Equal(t, "upstream-test", r.URL.Query().Get("key"))
				} else {
					assert.Empty(t, r.URL.RawQuery)
					assert.Equal(t, "upstream-test", r.Header.Get("x-goog-api-key"))
				}
				if tc.retry && tc.status == http.StatusOK && n == 1 {
					http.Error(w, "retry this", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", tc.mime)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer up.Close()
			ch := model.Channel{Id: 1, Type: tc.kind, Status: common.ChannelStatusEnabled, Key: "upstream-test", BaseURL: &up.URL,
				Group: "default", Models: alias, ModelMapping: common.GetPointer(`{"unpriced-count-alias":"gemini-4-hydrogen"}`),
				AutoBan: common.GetPointer(0), OtherSettings: `{"vertex_key_type":"api_key"}`, HeaderOverride: common.GetPointer(`{"X-Override":"count"}`),
				StatusCodeMapping: common.GetPointer(`{"400":"422"}`), Setting: common.GetPointer(`{"system_prompt":"must not be injected"}`)}
			wantCalls := int32(1)
			if tc.retry {
				common.RetryTimes = 1
			}
			if tc.retry && tc.status == http.StatusOK {
				wantCalls++
				require.NoError(t, db.Create(&ch).Error)
				require.NoError(t, ch.AddAbilities(db))
				t.Cleanup(func() {
					assert.NoError(t, db.Where("channel_id = ?", ch.Id).Delete(&model.Ability{}).Error)
					assert.NoError(t, db.Delete(&ch).Error)
				})
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/"+alias+":countTokens?key=client-test&alt=sse", strings.NewReader(tc.body))
			defer common.CleanupBodyStorage(c)
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
			common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
			common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
			common.SetContextKey(c, constant.ContextKeyTokenKey, token.Key)
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, &ch, alias))
			Relay(c, types.RelayFormatGemini)
			assert.Equal(t, wantCalls, calls.Load())
			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.mime, rec.Header().Get("Content-Type"))
			assert.Equal(t, tc.response, rec.Body.String())
			checkQuota()
			var billed int64
			require.NoError(t, db.Model(&model.Log{}).Where("type IN ?", []int{model.LogTypeConsume, model.LogTypeRefund}).Count(&billed).Error)
			assert.Zero(t, billed)
		})
	}
}
