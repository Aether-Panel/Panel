package api

import (
	"net/http"
	"time"

	"github.com/SkyPanel/SkyPanel/v3/internal/middleware"
	"github.com/SkyPanel/SkyPanel/v3/internal/models"
	"github.com/SkyPanel/SkyPanel/v3/internal/response"
	"github.com/SkyPanel/SkyPanel/v3/internal/scopes"
	"github.com/SkyPanel/SkyPanel/v3/internal/services"
	"github.com/gin-gonic/gin"
)

func registerUserSettings(g *gin.RouterGroup) {
	g.Handle("GET", "", middleware.RequiresPermission(scopes.ScopeLogin), getUserSettings)
	g.Handle("PUT", "/:key", middleware.RequiresPermission(scopes.ScopeLogin), setUserSetting)
	g.Handle("OPTIONS", "", response.CreateOptions("GET", "PUT"))
}

// @Summary Get a user setting
// @Description Gets all settings specific to the current user
// @Success 200 {object} models.UserSettingsView
// @Failure 500 {object} skypanel.ErrorResponse
// @Tags User Settings
// @Router /api/usersettings [get]
// @Security OAuth2Application[login]
func getUserSettings(c *gin.Context) {
	db := middleware.GetDatabase(c)
	uss := &services.UserSettings{DB: db}

	user := c.MustGet("user").(*models.User)

	results, err := uss.GetAllForUser(user.ID)
	if response.HandleError(c, err, http.StatusInternalServerError) {
		return
	}

	c.JSON(http.StatusOK, results)
}

// @Summary Update a user setting
// @Description Updates the value of a user setting
// @Success 204 {object} nil
// @Failure 400 {object} skypanel.ErrorResponse
// @Failure 500 {object} skypanel.ErrorResponse
// @Param key path string true "The config key"
// @Param value body models.ChangeUserSetting true "The new value for the setting"
// @Tags User Settings
// @Router /api/usersettings/{key} [PUT]
// @Security OAuth2Application[login]
func setUserSetting(c *gin.Context) {
	key := c.Param("key")
	db := middleware.GetDatabase(c)
	uss := &services.UserSettings{DB: db}

	user := c.MustGet("user").(*models.User)

	var model models.ChangeUserSetting
	if err := c.BindJSON(&model); response.HandleError(c, err, http.StatusBadRequest) {
		return
	}

	value := model.Value
	var sessionLifetime time.Duration
	isSessionSetting := key == services.UserSessionExpirationKey
	if isSessionSetting {
		parsed, canonical, err := services.ParseSessionExpiration(model.Value)
		if response.HandleError(c, err, http.StatusBadRequest) {
			return
		}
		value = canonical
		sessionLifetime = parsed
	}

	err := uss.Update(&models.UserSetting{
		Key:    key,
		UserID: user.ID,
		Value:  value,
	})

	if response.HandleError(c, err, http.StatusInternalServerError) {
		return
	}

	// Apply the new session lifetime immediately to the caller's active browser session.
	if isSessionSetting {
		if _, isClient := c.Get("client"); !isClient && c.Request.Header.Get("Authorization") == "" {
			if token, cookieErr := c.Cookie("skypanel_auth"); cookieErr == nil && token != "" {
				ss := &services.Session{DB: db}
				if refErr := ss.RefreshTokenExpiration(token, sessionLifetime); refErr == nil {
					middleware.SetAuthCookie(c, token, int(sessionLifetime/time.Second))
				}
			}
		}
	}

	c.Status(http.StatusNoContent)
}
