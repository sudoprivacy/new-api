// sudoapi: Make model lookup use the caller's model catalog.

package controller

import (
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

func tokenModelCatalog(c *gin.Context) ([]string, []string, error) {
	acceptUnsetRatioModel := operation_setting.SelfUseModeEnabled
	if !acceptUnsetRatioModel {
		if userID := c.GetInt("id"); userID > 0 {
			userSettings, _ := model.GetUserSetting(userID, false)
			acceptUnsetRatioModel = userSettings.AcceptUnsetRatioModel
		}
	}

	groups, err := getModelListGroups(c)
	if err != nil {
		return nil, nil, err
	}
	ownerGroups := groups.ownerGroups
	modelLimitEnabled := common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled)
	var modelAllowlist map[string]bool
	if modelLimitEnabled {
		value, _ := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
		modelAllowlist, _ = value.(map[string]bool)
	}
	models := service.GetGroupsEnabledModels(ownerGroups)
	userModelNames := make([]string, 0, len(models))
	for _, modelName := range models {
		if modelLimitEnabled {
			matchingName := ratio_setting.FormatMatchingModelName(modelName)
			if !modelAllowlist[modelName] && !modelAllowlist[matchingName] {
				continue
			}
		}
		if !acceptUnsetRatioModel && !helper.HasModelBillingConfig(modelName) {
			continue
		}
		userModelNames = append(userModelNames, modelName)
	}
	return userModelNames, ownerGroups, nil
}

func catalogModel(modelName string, ownerByModel map[string]string, ownerGroups []string) dto.OpenAIModels {
	entry := buildOpenAIModel(modelName, ownerByModel)
	entry.AnthropicThinkingMode = service.RoutedClaudeThinkingMode(modelName, ownerGroups)
	return entry
}

func RetrieveModel(c *gin.Context, modelType int) {
	modelName := c.Param("model")
	names, groups, err := tokenModelCatalog(c)
	if err != nil {
		writeModelLookupError(c, modelType, http.StatusInternalServerError, "Could not load the model catalog.")
		return
	}
	if !slices.Contains(names, modelName) {
		writeModelLookupError(c, modelType, http.StatusNotFound, fmt.Sprintf("The model '%s' is unavailable.", modelName))
		return
	}

	entry := catalogModel(modelName, getPreferredModelOwners([]string{modelName}, groups), groups)
	if modelType == constant.ChannelTypeAnthropic {
		c.JSON(http.StatusOK, dto.NewAnthropicModel(entry, time.Unix(int64(entry.Created), 0).UTC().Format(time.RFC3339)))
		return
	}
	c.JSON(http.StatusOK, entry)
}

func writeModelLookupError(c *gin.Context, modelType int, status int, message string) {
	if modelType == constant.ChannelTypeAnthropic {
		errorType := "api_error"
		if status == http.StatusNotFound {
			errorType = "not_found_error"
		}
		body := gin.H{"type": "error", "error": types.ClaudeError{Type: errorType, Message: message}}
		if requestID := c.GetString(common.RequestIdKey); requestID != "" {
			body["request_id"] = requestID
		}
		c.JSON(status, body)
		return
	}
	apiError := types.OpenAIError{Message: message, Type: "server_error", Code: "model_catalog_unavailable"}
	if status == http.StatusNotFound {
		apiError.Type = "invalid_request_error"
		apiError.Param = "model"
		apiError.Code = "model_not_found"
	}
	c.JSON(status, gin.H{"error": apiError})
}
