package handlers

import (
	"net/http"
	"strings"
	"time"

	"patchman-be/internal/models"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type CookieHandler struct {
	db *gorm.DB
}

func NewCookieHandler(db *gorm.DB) *CookieHandler {
	return &CookieHandler{db: db}
}

type setCookieInput struct {
	ID        string  `json:"id"`
	Domain    string  `json:"domain" binding:"required"`
	Name      string  `json:"name" binding:"required"`
	Value     string  `json:"value"`
	Path      string  `json:"path"`
	Secure    bool    `json:"secure"`
	HttpOnly  bool    `json:"httpOnly"`
	SameSite  string  `json:"sameSite"`
	ExpiresAt *string `json:"expiresAt"` // ISO 8601; empty or absent = session cookie
}

// parseCookieExpiry reads the optional ISO 8601 expiry. ok is false only for
// a value that is set but unreadable.
func parseCookieExpiry(raw *string) (t *time.Time, ok bool) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, true
	}
	v, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*raw))
	if err != nil {
		return nil, false
	}
	v = v.UTC()
	return &v, true
}

// pruneExpiredCookies deletes the user's cookies whose expiry has passed, so
// they are neither listed nor sent again.
func (h *CookieHandler) pruneExpiredCookies(userID string) {
	h.db.Where("user_id = ? AND expires_at IS NOT NULL AND expires_at < ?", userID, time.Now().UTC()).
		Delete(&models.CookieJar{})
}

func (h *CookieHandler) List(c *gin.Context) {
	userID := c.GetString("userID")
	domain := c.Query("domain")

	h.pruneExpiredCookies(userID)

	query := h.db.Where("user_id = ?", userID)
	if domain != "" {
		query = query.Where("domain = ?", domain)
	}

	var cookies []models.CookieJar
	if err := query.Order("domain ASC, name ASC").Find(&cookies).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch cookies"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"data": cookies})
}

func (h *CookieHandler) Set(c *gin.Context) {
	userID := c.GetString("userID")

	var input setCookieInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	path := input.Path
	if path == "" {
		path = "/"
	}
	expiresAt, ok := parseCookieExpiry(input.ExpiresAt)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expiresAt must be an ISO 8601 date"})
		return
	}
	// An expiry in the past is how a server deletes a cookie (Max-Age=0 or
	// an old Expires): drop any stored copy instead of saving it.
	if expiresAt != nil && expiresAt.Before(time.Now().UTC()) {
		h.db.Where("user_id = ? AND domain = ? AND name = ? AND path = ?",
			userID, input.Domain, input.Name, path).Delete(&models.CookieJar{})
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": true}})
		return
	}

	// Check if a cookie with same domain+name+path already exists for this user
	var existing models.CookieJar
	err := h.db.Where("user_id = ? AND domain = ? AND name = ? AND path = ?",
		userID, input.Domain, input.Name, path).First(&existing).Error

	if err == nil {
		// Update existing cookie
		updates := map[string]interface{}{
			"value":      input.Value,
			"secure":     input.Secure,
			"http_only":  input.HttpOnly,
			"same_site":  input.SameSite,
			"expires_at": expiresAt,
		}

		if err := h.db.Model(&existing).Updates(updates).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update cookie"})
			return
		}

		h.db.First(&existing, "id = ?", existing.ID)
		c.JSON(http.StatusOK, gin.H{"data": existing})
		return
	}

	// Create new cookie
	newID, ok := pickID(input.ID)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid id format"})
		return
	}

	cookie := models.CookieJar{
		ID:        newID,
		UserID:    userID,
		Domain:    input.Domain,
		Name:      input.Name,
		Value:     input.Value,
		Path:      path,
		Secure:    input.Secure,
		HttpOnly:  input.HttpOnly,
		SameSite:  input.SameSite,
		ExpiresAt: expiresAt,
	}

	if err := h.db.Create(&cookie).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create cookie"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"data": cookie})
}

func (h *CookieHandler) Delete(c *gin.Context) {
	userID := c.GetString("userID")
	id := c.Param("id")

	var cookie models.CookieJar
	if err := h.db.Where("id = ? AND user_id = ?", id, userID).First(&cookie).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Cookie not found"})
		return
	}

	if err := h.db.Delete(&cookie).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete cookie"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{"message": "Cookie deleted"}})
}

func (h *CookieHandler) Clear(c *gin.Context) {
	userID := c.GetString("userID")
	domain := c.Query("domain")

	query := h.db.Where("user_id = ?", userID)
	if domain != "" {
		query = query.Where("domain = ?", domain)
	}

	if err := query.Delete(&models.CookieJar{}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to clear cookies"})
		return
	}

	msg := "All cookies cleared"
	if domain != "" {
		msg = "Cookies cleared for domain: " + domain
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{"message": msg}})
}
