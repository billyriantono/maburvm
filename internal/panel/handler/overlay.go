package handler

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"
	"gorm.io/gorm"

	"github.com/maburvm/panel/internal/panel/middleware"
	"github.com/maburvm/panel/internal/panel/service"
)

// OverlayHandler serves the private network overlay: the WireGuard mesh
// between the nodes staff enable it on. Staff only. No answer carries a
// private key; those never leave their nodes.
type OverlayHandler struct {
	svc *service.OverlayService
}

// RegisterOverlayRoutes registers the overlay routes.
func RegisterOverlayRoutes(e *echo.Echo, svc *service.OverlayService, db *gorm.DB) {
	h := &OverlayHandler{svc: svc}
	g := e.Group("/api/v1/overlay", middleware.RequireAuth(db))
	g.GET("", h.Get, middleware.RequirePermission("node:read"))
	g.PUT("/settings", h.SetRange, middleware.RequirePermission("node:update"))
	g.PUT("/nodes/:nodeId", h.Enable, middleware.RequirePermission("node:update"))
	g.DELETE("/nodes/:nodeId", h.Disable, middleware.RequirePermission("node:update"))
	g.POST("/check", h.Check, middleware.RequirePermission("node:update"))
}

func overlayError(c echo.Context, err error) error {
	switch {
	case errors.Is(err, service.ErrNodeNotFound):
		return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "Node not found"})
	case errors.Is(err, service.ErrOverlayNotEnabled):
		return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "The overlay is not enabled on that node"})
	case errors.Is(err, service.ErrOverlay):
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
	}
	return c.JSON(http.StatusInternalServerError, map[string]interface{}{"error": "Internal Server Error", "message": err.Error()})
}

func (h *OverlayHandler) view(c echo.Context) error {
	v, err := h.svc.View(c.Request().Context())
	if err != nil {
		return overlayError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"success": true, "data": v})
}

// Get handles GET /overlay: the range, the enabled nodes and every pair's link.
func (h *OverlayHandler) Get(c echo.Context) error { return h.view(c) }

// SetRange handles PUT /overlay/settings {range}, while no node is enabled.
func (h *OverlayHandler) SetRange(c echo.Context) error {
	var req struct {
		Range string `json:"range"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "invalid request body"})
	}
	if err := h.svc.SetRange(c.Request().Context(), req.Range); err != nil {
		return overlayError(c, err)
	}
	return h.view(c)
}

// Enable handles PUT /overlay/nodes/:nodeId {listen_port, endpoint}: the node
// joins the mesh, or its port or endpoint changes.
func (h *OverlayHandler) Enable(c echo.Context) error {
	var in service.OverlayNodeInput
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "invalid request body"})
	}
	if err := h.svc.Enable(c.Request().Context(), c.Param("nodeId"), in); err != nil {
		return overlayError(c, err)
	}
	return h.view(c)
}

// Disable handles DELETE /overlay/nodes/:nodeId. ?force=true takes out a node
// that does not answer.
func (h *OverlayHandler) Disable(c echo.Context) error {
	if err := h.svc.Disable(c.Request().Context(), c.Param("nodeId"), c.QueryParam("force") == "true"); err != nil {
		return overlayError(c, err)
	}
	return h.view(c)
}

// Check handles POST /overlay/check: every enabled node is asked now.
func (h *OverlayHandler) Check(c echo.Context) error {
	v, err := h.svc.Check(c.Request().Context())
	if err != nil {
		return overlayError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"success": true, "data": v})
}
