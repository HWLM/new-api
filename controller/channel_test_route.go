package controller

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	claudechannel "github.com/QuantumNous/new-api/relay/channel/claude"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

// validateAndNormalizeTestRouteRules validates a channel's test route settings
// (regex rules + optional judge fallback) and normalizes defaults for storage:
//   - test_route_rules: trimmed; text equivalent to built-in defaults stored as ""
//   - test_route_judge_questions: trimmed/deduplicated; list equivalent to built-in
//     default questions is removed so channel tracks defaults cleanly
//   - test_route_judge_prompt: trimmed; text equivalent to legacy default stored as ""
//   - test_route_judge_threshold: 0 (default) or within (0, 1]
//   - test_route_judge_enabled: requires global judge service URL + API key + model
func validateAndNormalizeTestRouteRules(channel *model.Channel) error {
	if channel == nil || channel.Setting == nil || strings.TrimSpace(*channel.Setting) == "" {
		return nil
	}
	settings := channel.GetSetting()
	settingJSON := *channel.Setting
	changed := false

	if settings.TestRouteRules != "" {
		if err := claudechannel.ValidateTestRouteRules(settings.TestRouteRules); err != nil {
			return err
		}
		normalized := claudechannel.NormalizeTestRouteRulesForStorage(settings.TestRouteRules)
		if normalized != settings.TestRouteRules {
			updated, err := sjson.Set(settingJSON, "test_route_rules", normalized)
			if err != nil {
				return fmt.Errorf("failed to normalize test_route_rules: %w", err)
			}
			settingJSON = updated
			changed = true
		}
	}

	if err := service.ValidateTestRouteJudgeQuestions(settings.TestRouteJudgeQuestions); err != nil {
		return err
	}
	if len(settings.TestRouteJudgeQuestions) > 0 {
		normalizedQuestions := service.NormalizeTestRouteJudgeQuestionsForStorage(settings.TestRouteJudgeQuestions)
		if len(normalizedQuestions) == 0 {
			updated, err := sjson.Delete(settingJSON, "test_route_judge_questions")
			if err != nil {
				return fmt.Errorf("failed to normalize test_route_judge_questions: %w", err)
			}
			settingJSON = updated
			changed = true
		} else {
			updated, err := sjson.Set(settingJSON, "test_route_judge_questions", normalizedQuestions)
			if err != nil {
				return fmt.Errorf("failed to normalize test_route_judge_questions: %w", err)
			}
			if updated != settingJSON {
				settingJSON = updated
				changed = true
			}
		}
		if settings.TestRouteJudgePrompt != "" {
			updated, err := sjson.Set(settingJSON, "test_route_judge_prompt", "")
			if err != nil {
				return fmt.Errorf("failed to clear legacy test_route_judge_prompt: %w", err)
			}
			settingJSON = updated
			changed = true
		}
	} else {
		if err := service.ValidateTestRouteJudgePrompt(settings.TestRouteJudgePrompt); err != nil {
			return err
		}
		if settings.TestRouteJudgePrompt != "" {
			normalizedPrompt := service.NormalizeTestRouteJudgePromptForStorage(settings.TestRouteJudgePrompt)
			if normalizedPrompt != settings.TestRouteJudgePrompt {
				updated, err := sjson.Set(settingJSON, "test_route_judge_prompt", normalizedPrompt)
				if err != nil {
					return fmt.Errorf("failed to normalize test_route_judge_prompt: %w", err)
				}
				settingJSON = updated
				changed = true
			}
		}
	}

	if err := service.ValidateTestRouteJudgeThreshold(settings.TestRouteJudgeThreshold); err != nil {
		return err
	}

	if settings.TestRouteJudgeEnabled && !service.GetTestRouteJudgeStatus().Ready {
		return fmt.Errorf("启用判定服务前，请先在系统设置 → 安全与限制 → 蒸馏检测 → 判定服务中配置地址、密钥和模型")
	}

	if changed {
		channel.Setting = common.GetPointer[string](settingJSON)
	}
	return nil
}

// GetTestRouteJudgeStatus reports whether the global judge service (address, key,
// model) is fully configured so the channel editor can enable/disable the option
// without exposing any secret key.
func GetTestRouteJudgeStatus(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    service.GetTestRouteJudgeStatus(),
	})
}

type matchTestRouteRequest struct {
	Rules          string                       `json:"rules"`
	Text           string                       `json:"text"`
	JudgeEnabled   bool                         `json:"judge_enabled"`
	JudgePrompt    string                       `json:"judge_prompt"`
	JudgeQuestions []dto.TestRouteJudgeQuestion `json:"judge_questions"`
	JudgeThreshold float64                      `json:"judge_threshold"`
}

// MatchTestRouteRules is the admin test endpoint for test-request detection:
// POST /api/channel/test_route/match.
// It runs regex rules first; when regex misses and judge_enabled is true (with
// non-empty text), it invokes the Jev judge service live (bypassing cache) and
// returns the highest judge score, matched question, per-question breakdown,
// threshold, latency, and final routing verdict.
func MatchTestRouteRules(c *gin.Context) {
	var request matchTestRouteRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"hit":   false,
			"line":  0,
			"error": err.Error(),
		})
		return
	}
	hit, line, err := claudechannel.TestRouteMatchText(request.Rules, request.Text)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"hit":   false,
			"line":  0,
			"error": err.Error(),
		})
		return
	}
	if hit {
		c.JSON(http.StatusOK, gin.H{
			"hit":          true,
			"line":         line,
			"source":       "regex",
			"judge_called": false,
			"error":        "",
		})
		return
	}

	if request.JudgeEnabled && strings.TrimSpace(request.Text) != "" {
		if qErr := service.ValidateTestRouteJudgeQuestions(request.JudgeQuestions); qErr != nil {
			c.JSON(http.StatusOK, gin.H{
				"hit":   false,
				"line":  0,
				"error": qErr.Error(),
			})
			return
		}
		if len(request.JudgeQuestions) == 0 {
			if promptErr := service.ValidateTestRouteJudgePrompt(request.JudgePrompt); promptErr != nil {
				c.JSON(http.StatusOK, gin.H{
					"hit":   false,
					"line":  0,
					"error": promptErr.Error(),
				})
				return
			}
		}
		if thresholdErr := service.ValidateTestRouteJudgeThreshold(request.JudgeThreshold); thresholdErr != nil {
			c.JSON(http.StatusOK, gin.H{
				"hit":   false,
				"line":  0,
				"error": thresholdErr.Error(),
			})
			return
		}
		stateDoc := "[current ask]\n" + strings.TrimSpace(request.Text)
		res := service.JudgeTestRouteQuestions(c.Request.Context(), stateDoc, request.JudgeQuestions, request.JudgePrompt, request.JudgeThreshold, false)
		c.JSON(http.StatusOK, gin.H{
			"hit":                         res.Hit,
			"line":                        0,
			"source":                      "judge",
			"judge_called":                true,
			"judge_score":                 res.Score,
			"judge_threshold":             res.Threshold,
			"judge_matched_question_id":   res.MatchedQuestionID,
			"judge_matched_question_name": res.MatchedQuestionName,
			"judge_question_scores":       res.QuestionScores,
			"judge_duration_ms":           res.DurationMs,
			"judge_skipped":               res.Skipped,
			"judge_error":                 res.Error,
			"error":                       "",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"hit":          false,
		"line":         0,
		"source":       "regex",
		"judge_called": false,
		"error":        "",
	})
}
