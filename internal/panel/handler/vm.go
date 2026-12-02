// Package handler provides HTTP handlers for VM management
package handler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/maburvm/panel/internal/panel/authz"
	"github.com/maburvm/panel/internal/panel/middleware"
	"github.com/maburvm/panel/internal/panel/repository"
	"github.com/maburvm/panel/internal/panel/service"
	"github.com/maburvm/panel/internal/panel/vnc"
	"github.com/maburvm/panel/internal/shared/models"
	"github.com/maburvm/panel/internal/shared/safefetch"
	"gorm.io/gorm"
)

// VMHandler handles HTTP requests for VM management
type VMHandler struct {
	service       *service.VMService
	vncService    *service.VNCService
	vncProxy      *vnc.ProxyServer
	sshKeyService *service.SSHKeyService
	recipeService *service.RecipeService
	authz         *authz.Authorizer
	// audit records VM lifecycle actions to audit_logs. Set by RegisterVMRoutes
	// (which has the db handle). May be nil in tests/constructors that don't wire
	// it; logVMActivity is a no-op in that case.
	audit *repository.AuditRepository
	// imageService resolves a create-from-image source. Set by SetImageService
	// from the server wiring; nil in tests, in which case source_image_id is
	// ignored.
	imageService *service.ImageService
}

// SetImageService injects the image service used to resolve a create-from-image
// source. Called from server wiring after construction.
func (h *VMHandler) SetImageService(s *service.ImageService) { h.imageService = s }

// NewVMHandler creates a new VMHandler instance
func NewVMHandler(service *service.VMService, vncService *service.VNCService, vncProxy *vnc.ProxyServer, sshKeyService *service.SSHKeyService, recipeService *service.RecipeService, authorizer *authz.Authorizer) *VMHandler {
	return &VMHandler{
		service:       service,
		vncService:    vncService,
		vncProxy:      vncProxy,
		sshKeyService: sshKeyService,
		recipeService: recipeService,
		authz:         authorizer,
	}
}

// NewVMHandlerWithoutVNC creates a new VMHandler instance without VNC service (for backward compatibility)
func NewVMHandlerWithoutVNC(service *service.VMService, authorizer *authz.Authorizer) *VMHandler {
	return &VMHandler{
		service:    service,
		vncService: nil,
		vncProxy:   nil,
		authz:      authorizer,
	}
}

// vmAccessChecker is the service-side access rule (service.CheckVMAccess)
// for one VM.
type vmAccessChecker interface {
	AccessVM(ctx context.Context, vmID, userID string, isAdmin bool, need service.AccessNeed) error
}

// vmSuspended is the answer to a customer acting on a suspended VM.
func vmSuspended(c echo.Context) error {
	return c.JSON(http.StatusForbidden, map[string]interface{}{
		"error":   "Forbidden",
		"message": "This VM is suspended. Contact support to restore service.",
	})
}

// vmAccessDenied answers a refused VM-scoped request: 403 for a suspended VM
// or a member whose role only views, 404 for everything else, so a client
// cannot probe which VM IDs exist.
func vmAccessDenied(c echo.Context, err error) {
	switch {
	case errors.Is(err, service.ErrVMSuspended):
		_ = vmSuspended(c)
	case errors.Is(err, service.ErrMemberReadOnly):
		_ = c.JSON(http.StatusForbidden, map[string]interface{}{
			"error":   "Forbidden",
			"code":    "member_read_only",
			"message": "Your role in this account lets you view this VM, not change it.",
		})
	default:
		_ = c.JSON(http.StatusNotFound, map[string]interface{}{
			"error":   "Not Found",
			"message": "VM not found",
		})
	}
}

// authorizeVMAccess is the one guard in front of every VM-scoped route here.
// Admins may act on any VM; everyone else as service.CheckVMAccess says: the
// owner and the account's members, a member changing nothing unless their
// role operates, and nobody changing a suspended VM.
//
// It returns true when the caller is authorized. When not, it writes the
// response (401 if unauthenticated, see vmAccessDenied otherwise) and returns
// false; the caller should then `return nil`.
func authorizeVMAccess(c echo.Context, svc vmAccessChecker, vmID string, need service.AccessNeed) bool {
	userCtx, ok := middleware.GetUserContext(c)
	if !ok {
		_ = c.JSON(http.StatusUnauthorized, map[string]interface{}{
			"error":   "Unauthorized",
			"message": "authentication required",
		})
		return false
	}
	if userCtx.Role == models.RoleAdmin {
		return true
	}
	if err := svc.AccessVM(c.Request().Context(), vmID, userCtx.ID.String(), false, need); err != nil {
		vmAccessDenied(c, err)
		return false
	}
	return true
}

// resolveSSHKeys turns saved key IDs into authorized_keys lines, from the keys
// of each owner given: the caller and the VM's account, so a team member picks
// from the account's keys and their own. A key of anyone else is skipped.
func (h *VMHandler) resolveSSHKeys(ctx context.Context, ids []string, owners ...string) ([]string, error) {
	out, seen := []string{}, map[string]bool{}
	for i, o := range owners {
		if o == "" || slices.Contains(owners[:i], o) {
			continue
		}
		keys, err := h.sshKeyService.ResolvePublicKeys(ctx, o, ids)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out, nil
}

// isReadRequest reports a request that cannot change anything.
func isReadRequest(c echo.Context) bool {
	m := c.Request().Method
	return m == http.MethodGet || m == http.MethodHead
}

// methodNeed is what a request needs by its method: anything but a read
// counts as a change, so a route added later is refused on a suspended VM
// without having to ask.
func methodNeed(c echo.Context) service.AccessNeed {
	if isReadRequest(c) {
		return service.AccessRead
	}
	return service.AccessChange
}

// authorizeVM guards a VM-scoped route by its method.
func (h *VMHandler) authorizeVM(c echo.Context, vmID string) bool {
	return authorizeVMAccess(c, h.service, vmID, methodNeed(c))
}

// authorizeVMOwner is for deleting the VM, and for reads that hand over
// control (the console): walking away from a suspended VM is always
// permitted, but a member whose role only views may do neither.
func (h *VMHandler) authorizeVMOwner(c echo.Context, vmID string) bool {
	return authorizeVMAccess(c, h.service, vmID, service.AccessOperate)
}

// authorizeVMChange guards an action that changes a VM or makes something out
// of it, whatever the HTTP method.
//
// Suspension is the provider withholding service. Without this, the owner of a
// suspended VM could simply call unsuspend, or force-stop then start, or
// reinstall, or clone it, and be running again, because every one of those is
// an action they are otherwise entitled to on their own machine.
func (h *VMHandler) authorizeVMChange(c echo.Context, vmID string) bool {
	return authorizeVMAccess(c, h.service, vmID, service.AccessChange)
}

// clientNetworkSelectionDenied writes a generic, non-topology-leaking 4xx
// response when a RoleClient attempts a prohibited infrastructure/network
// selection (node, IP pool, requested IP, managed network, CPU model, nonzero
// bandwidth/VLAN, custom NIC, VLAN/anti-spoof changes, or a destination node for
// clone/migration). It deliberately does NOT reveal which field or which node/
// pool/VLAN exists so a client cannot probe topology.
func clientNetworkSelectionDenied(c echo.Context) error {
	return c.JSON(http.StatusForbidden, map[string]interface{}{
		"error":   "Forbidden",
		"message": "clients may not select VM network or infrastructure placement; this is assigned automatically",
	})
}

// templateNotOffered answers a customer who picked a system their plan does
// not include.
func templateNotOffered(c echo.Context) error {
	return c.JSON(http.StatusForbidden, map[string]interface{}{
		"error":   "Forbidden",
		"code":    "template_not_offered",
		"message": "This operating system is not included in this server's plan. Choose another one, or contact support to order it.",
	})
}

// vmMoving answers a change refused because the VM is being moved to another
// node, or restored: a conflict that clears when that ends, not a server fault.
func vmMoving(c echo.Context, err error) error {
	code := "vm_migrating"
	if errors.Is(err, service.ErrVMRestoring) {
		code = "vm_restoring"
	}
	return c.JSON(http.StatusConflict, map[string]interface{}{"error": "Conflict", "code": code, "message": err.Error()})
}

// restoreConflict answers a restore refused because of the state the VM or
// snapshot is in (the VM is not shut off, the snapshot not complete).
func restoreConflict(c echo.Context, err error) error {
	code := "vm_not_stopped"
	if errors.Is(err, service.ErrSnapshotNotComplete) {
		code = "snapshot_not_complete"
	}
	return c.JSON(http.StatusConflict, map[string]interface{}{"error": "Conflict", "code": code, "message": err.Error()})
}

// vmBusy reports a change refused while the VM is being moved or restored.
func vmBusy(err error) bool {
	return errors.Is(err, service.ErrVMMigrating) || errors.Is(err, service.ErrVMRestoring)
}

// isClientRole reports whether the caller is an authenticated non-admin (client).
// Unauthenticated callers return false so the dedicated 401 path elsewhere owns
// that case.
func isClientRole(c echo.Context) bool {
	u, ok := middleware.GetUserContext(c)
	return ok && u.Role != models.RoleAdmin
}

// selfServiceDisabled is the answer to a customer action the operator has
// switched off. what names it, e.g. "Ordering a server".
func selfServiceDisabled(c echo.Context, what string) error {
	return c.JSON(http.StatusForbidden, map[string]interface{}{
		"error":   "Forbidden",
		"code":    "self_service_disabled",
		"message": what + " is not available here. Contact support to order it.",
	})
}

// applyClientVMPolicy enforces the Gate-1 client networking policy on VM
// creation. For a RoleClient it rejects any explicit infrastructure/network
// selection (node, IP pool, requested IP, managed network, CPU model, nonzero
// bandwidth, nonzero VLAN) and otherwise forces AutoAssignIP so the VM lands on a
// reachable public address. A customer also orders by plan: the size they send
// is dropped and the plan decides it, with its speed cap and transfer quota.
// Admins pass through unchanged. It returns true when
// it has committed a response (the caller must `return nil`); false to continue.
func (h *VMHandler) applyClientVMPolicy(c echo.Context, userCtx *middleware.UserContext, req *CreateVMRequest, createReq *service.CreateVMRequest) bool {
	// Admins retain full control; nothing to enforce.
	if userCtx.Role == models.RoleAdmin {
		return false
	}
	// Reject an explicit client-supplied infrastructure/network choice. Default
	// (empty/zero) values are allowed; only a concrete, nonzero choice blocks.
	if req.NodeID != "" || req.IPPoolID != "" || req.IPv6PoolID != "" || req.RequestedIP != "" ||
		req.ManagedNetworkID != "" || req.CPUModel != "" || req.Hardware != nil ||
		req.BandwidthMbps != 0 || req.VLANID != 0 || req.MACAddress != "" {
		_ = clientNetworkSelectionDenied(c)
		return true
	}
	if req.PlanID == "" {
		_ = c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"code":    "plan_required",
			"message": "Choose a plan. Servers are ordered by plan, not by a custom size.",
		})
		return true
	}
	createReq.PlanRequired = true
	createReq.Resources = models.Resources{}
	// Permitted auto-only request: clients cannot pick a pool or network, so
	// force automatic public IP assignment.
	createReq.AutoAssignIP = true
	return false
}

// ============================================================================
// Create VM
// ============================================================================

// CreateVMRequest represents a request to create a new VM
type CreateVMRequest struct {
	Hostname         string           `json:"hostname" validate:"required,max=100"`
	OSTemplateID     string           `json:"os_template_id" validate:"required,uuid"`
	Resources        models.Resources `json:"resources" validate:"required"`
	NodeID           string           `json:"node_id,omitempty" validate:"omitempty,uuid"`
	PlanID           string           `json:"plan_id,omitempty" validate:"omitempty,uuid"`
	IPPoolID         string           `json:"ip_pool_id,omitempty" validate:"omitempty,uuid"`
	IPv6PoolID       string           `json:"ipv6_pool_id,omitempty" validate:"omitempty,uuid"`
	RequestedIP      string           `json:"requested_ip,omitempty" validate:"omitempty,ip"`
	BandwidthMbps    int              `json:"bandwidth_mbps,omitempty" validate:"omitempty,min=0,max=10000"`
	VLANID           int              `json:"vlan_id,omitempty" validate:"omitempty,min=0,max=4094"`
	CPUModel         string           `json:"cpu_model,omitempty" validate:"omitempty,max=64"`
	UserData         string           `json:"user_data,omitempty" validate:"omitempty,max=65536"`
	ManagedNetworkID string           `json:"managed_network_id,omitempty" validate:"omitempty,uuid"`
	// MACAddress is the first card's MAC (staff only); empty derives one.
	MACAddress string `json:"mac_address,omitempty" validate:"omitempty,max=17"`
	// VPCID places the VM in one of the caller's own VPCs. Ownership is verified
	// in the service, so another tenant's id simply fails to resolve.
	VPCID string `json:"vpc_id,omitempty" validate:"omitempty,uuid"`
	// Region is the location the customer chose (id or slug).
	Region   string `json:"region,omitempty"`
	RecipeID string `json:"recipe_id,omitempty" validate:"omitempty,uuid"`
	// Password sets the new guest's root password. RegeneratePassword (with an
	// empty Password) asks the server to generate one and return it once.
	Password           string `json:"password,omitempty" validate:"omitempty,min=8,max=128"`
	RegeneratePassword bool   `json:"regenerate_password,omitempty"`
	// SSHKeyIDs are the user's saved SSH keys to inject into the new guest.
	SSHKeyIDs []string `json:"ssh_key_ids,omitempty"`
	// SSHPublicKeys are raw authorized_keys lines pasted at create time (in
	// addition to any saved SSHKeyIDs) — lets an admin add a key without saving it.
	SSHPublicKeys []string `json:"ssh_public_keys,omitempty"`
	// SourceImageID, when set, seeds the new VM's disk from a stored image
	// (Vultr/DO-style create-from-snapshot) instead of the OS template. The OS
	// template is derived from the image, so os_template_id is not required then.
	SourceImageID string `json:"source_image_id,omitempty" validate:"omitempty,uuid"`
	// Limits are the new VM's CPU and disk caps (staff only); absent takes the plan's.
	Limits *models.VMLimits `json:"limits,omitempty"`
	// Hardware is the new VM's virtual hardware (staff only); absent takes the
	// plan's. Its image adds what it needs (UEFI, Secure Boot, a TPM).
	Hardware *models.Hardware `json:"hardware,omitempty"`
	// AccountID orders the VM into a team account the caller is a member of
	// (with a role that operates); empty is the caller's own account.
	AccountID string `json:"account_id,omitempty" validate:"omitempty,uuid"`
	// ProjectID puts the new VM in one of that account's projects.
	ProjectID string `json:"project_id,omitempty" validate:"omitempty,uuid"`
	// IPv6 gives the VM an IPv6 prefix from its location, where its plan
	// includes one.
	IPv6 bool `json:"ipv6,omitempty"`
	// RecipeInputs fill the chosen recipe's {{key}} placeholders.
	RecipeInputs map[string]string `json:"recipe_inputs,omitempty"`
	// StoragePoolID puts the VM's disk in that pool, and so on its node
	// (staff only).
	StoragePoolID string `json:"storage_pool_id,omitempty"`
	// DriversISO, when os_template_id is an ISO, also puts the drivers ISO
	// staff chose in the VM's second CD drive.
	DriversISO bool `json:"drivers_iso,omitempty"`
}

// CreateVMResponse represents the response after creating a VM
type CreateVMResponse struct {
	ID        string `json:"id"`
	Hostname  string `json:"hostname"`
	Status    string `json:"status"`
	NodeID    string `json:"node_id"`
	JobID     int64  `json:"job_id"`
	VNCPort   int    `json:"vnc_port,omitempty"`
	CreatedAt string `json:"created_at"`
	// RootPassword is present only when the server generated a password for this
	// VM (regenerate_password with no explicit password) — shown to the user once.
	RootPassword string `json:"root_password,omitempty"`
}

// CreateVM handles POST /api/vms - Create a new VM
func (h *VMHandler) CreateVM(c echo.Context) error {
	var req CreateVMRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "Invalid request body",
		})
	}

	// Validate required fields. Either an OS template or a source image is
	// required — a create-from-image derives the template from the image.
	if req.Hostname == "" || (req.OSTemplateID == "" && req.SourceImageID == "") {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "Hostname and either an OS template or a source image are required",
		})
	}

	// Get the user from context (RequireAuth stores it under the "user" key).
	userCtx, ok := middleware.GetUserContext(c)
	if !ok {
		return c.JSON(http.StatusUnauthorized, map[string]interface{}{
			"error":   "Unauthorized",
			"message": "User not found in context",
		})
	}
	userID := userCtx.ID.String()
	if userCtx.Role != models.RoleAdmin && !h.service.SelfServiceAllowed(c.Request().Context(), service.SelfServiceOrder) {
		return selfServiceDisabled(c, "Ordering a server")
	}
	// The account the VM is ordered into: the caller's own, or a team account
	// they operate in. Its quota, plans and billing are what count.
	ownerID := userID
	if userCtx.Role != models.RoleAdmin {
		if req.AccountID != "" {
			ownerID = req.AccountID
		}
		if err := service.MayOrderInAccount(c.Request().Context(), h.service.DB(), userID, ownerID, req.ProjectID); err != nil {
			if refusedByAccount(c, err) {
				return nil
			}
			return teamError(c, err)
		}
	} else if req.ProjectID != "" {
		if err := service.ProjectBelongs(c.Request().Context(), h.service.DB(), req.ProjectID, ownerID); err != nil {
			return teamError(c, err)
		}
	}

	// A team member ordering into the account picks from its recipes, keys and
	// images beside their own, when their role there sees them: one limited to
	// chosen servers or projects uses their own only.
	shared := ownerID
	if ownerID != userID {
		if _, err := service.RequireAccountRole(c.Request().Context(), h.service.DB(), userID, ownerID, service.AccountCanView); err != nil {
			shared = userID
		}
	}

	// Resolve a selected recipe into the first-boot user-data (ownership-enforced).
	// An explicit user_data wins; the recipe fills it only when none was supplied.
	userData := req.UserData
	if userData == "" && req.RecipeID != "" && h.recipeService != nil {
		script, rerr := h.recipeService.ResolveScript(c.Request().Context(), shared, req.RecipeID, req.RecipeInputs)
		if errors.Is(rerr, service.ErrRecipeNotFound) && shared != userID {
			script, rerr = h.recipeService.ResolveScript(c.Request().Context(), userID, req.RecipeID, req.RecipeInputs)
		}
		if rerr != nil {
			if errors.Is(rerr, service.ErrRecipeNotFound) {
				return c.JSON(http.StatusNotFound, map[string]interface{}{
					"error":   "Not Found",
					"message": "Recipe not found",
				})
			}
			if errors.Is(rerr, service.ErrRecipeInvalid) {
				return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": rerr.Error()})
			}
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": "failed to resolve recipe: " + rerr.Error(),
			})
		}
		userData = script
	}

	// Resolve the selected SSH keys to authorized_keys lines (ownership-enforced),
	// so the new guest is actually loginable on first boot.
	var sshPublicKeys []string
	if len(req.SSHKeyIDs) > 0 && h.sshKeyService != nil {
		keys, kerr := h.resolveSSHKeys(c.Request().Context(), req.SSHKeyIDs, userID, shared)
		if kerr != nil {
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": "failed to resolve SSH keys: " + kerr.Error(),
			})
		}
		sshPublicKeys = keys
	}
	// Append raw keys pasted at create time (trimmed, non-empty).
	for _, raw := range req.SSHPublicKeys {
		if k := strings.TrimSpace(raw); k != "" {
			sshPublicKeys = append(sshPublicKeys, k)
		}
	}

	// Create VM
	createReq := &service.CreateVMRequest{
		UserID:           ownerID,
		AutoIPv6:         req.IPv6,
		Hostname:         req.Hostname,
		OSTemplateID:     req.OSTemplateID,
		Resources:        req.Resources,
		NodeID:           req.NodeID,
		PlanID:           req.PlanID,
		IPPoolID:         req.IPPoolID,
		IPv6PoolID:       req.IPv6PoolID,
		RequestedIP:      req.RequestedIP,
		BandwidthMbps:    req.BandwidthMbps,
		VLANID:           req.VLANID,
		CPUModel:         req.CPUModel,
		UserData:         userData,
		ManagedNetworkID: req.ManagedNetworkID,
		MACAddress:       req.MACAddress,
		VPCID:            req.VPCID,
		Region:           req.Region,
		// A customer must choose their location; placing them silently is not the
		// platform's call. Admin and integration callers may omit it and fall back
		// to the configured default, which is what keeps WHMCS provisioning working.
		RegionRequired:     userCtx.Role != models.RoleAdmin,
		Password:           req.Password,
		RegeneratePassword: req.RegeneratePassword,
		SSHPublicKeys:      sshPublicKeys,
	}
	createReq.DriversISO = req.DriversISO
	if userCtx.Role == models.RoleAdmin {
		createReq.Limits = req.Limits
		createReq.StoragePoolID = req.StoragePoolID
		createReq.Hardware = req.Hardware
	}

	// Every VM gets a root password, returned once, unless the caller set one.
	// That includes VMs created with SSH keys: a key lives on one device, and
	// the owner who is away from it still needs a way in (the console asks for
	// a password, never a key).
	if req.Password == "" {
		createReq.RegeneratePassword = true
	}

	// Create-from-image: resolve the stored image to a disk source (s3://<key>)
	// and derive the OS template from it. Ownership + readiness are enforced in
	// the service. This makes the new VM a full copy of the captured image.
	if req.SourceImageID != "" && h.imageService != nil {
		sourceRef, tmplID, ierr := h.imageService.ResolveSource(
			c.Request().Context(), req.SourceImageID, userCtx.ID, userCtx.Role == models.RoleAdmin)
		if errors.Is(ierr, service.ErrImageNotFound) && shared != userID {
			// A team account's own image, ordered into that account.
			if owner, perr := uuid.Parse(shared); perr == nil {
				sourceRef, tmplID, ierr = h.imageService.ResolveSource(c.Request().Context(), req.SourceImageID, owner, false)
			}
		}
		if ierr != nil {
			status, msg := http.StatusBadRequest, ierr.Error()
			if errors.Is(ierr, service.ErrImageNotFound) {
				status, msg = http.StatusNotFound, "Source image not found"
			} else if errors.Is(ierr, service.ErrImageNotReady) {
				msg = "Source image is not available yet"
			}
			return c.JSON(status, map[string]interface{}{"error": "Bad Request", "message": msg})
		}
		createReq.CloneSourceRef = sourceRef
		createReq.OSTemplateID = tmplID
	}

	// Gate-1 client networking policy: enforce AutoAssign/IP restriction for
	// clients and reject any explicit infrastructure/network selection before the
	// create reaches the service layer. Admins are unaffected.
	if h.applyClientVMPolicy(c, userCtx, &req, createReq) {
		return nil
	}

	resp, err := h.service.CreateVM(c.Request().Context(), createReq)
	if err != nil {
		if refusedByAccount(c, err) {
			return nil
		}
		switch {
		// A VPC the caller does not own must read as "not found", never as a
		// server fault, and must not confirm the id exists.
		case errors.Is(err, service.ErrRegionRequired), errors.Is(err, service.ErrRegionNoCapacity):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error": "Bad Request", "message": err.Error(),
			})
		case errors.Is(err, service.ErrRegionNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error": "Not Found", "message": "region not found",
			})
		case errors.Is(err, service.ErrVPCWrongRegion):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error": "Bad Request", "message": err.Error(),
			})
		// The node cannot carry the private network; the text says why.
		case errors.Is(err, service.ErrVPCNode):
			return c.JSON(http.StatusConflict, map[string]interface{}{"error": "Conflict", "message": err.Error()})
		case errors.Is(err, service.ErrVPCNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VPC not found",
			})
		case errors.Is(err, service.ErrHostnameExists):
			return c.JSON(http.StatusConflict, map[string]interface{}{
				"error":   "Conflict",
				"message": "Hostname already exists",
			})
		case errors.Is(err, service.ErrInvalidMAC):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
		case errors.Is(err, service.ErrMACInUse):
			return c.JSON(http.StatusConflict, map[string]interface{}{"error": "Conflict", "message": err.Error()})
		case errors.Is(err, service.ErrPlanRequired), errors.Is(err, service.ErrPlanInactive):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error": "Bad Request", "message": err.Error(),
			})
		case errors.Is(err, service.ErrTemplateNotOffered):
			return templateNotOffered(c)
		case errors.Is(err, service.ErrPlanNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error": "Not Found", "message": "Plan not found",
			})
		case errors.Is(err, service.ErrTemplateNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "OS template not found",
			})
		case errors.Is(err, service.ErrNodeNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "Node not found",
			})
		case errors.Is(err, service.ErrNoAvailableNodes):
			return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{
				"error":   "Service Unavailable",
				"message": "No available nodes for VM placement",
			})
		case errors.Is(err, service.ErrInvalidResources):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error":   "Bad Request",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrTemplateNotInstallable), errors.Is(err, service.ErrUEFINotSupported),
			errors.Is(err, service.ErrInvalidStoragePool), errors.Is(err, service.ErrNoDriversISO),
			errors.Is(err, service.ErrInvalidHardware), errors.Is(err, service.ErrHardwareUnavailable):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error":   "Bad Request",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrNoTierPool):
			return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{
				"error":   "Node Capacity Exceeded",
				"message": capacityMessage(c, err),
			})
		case errors.Is(err, service.ErrPoolNotAvailableOnNode):
			return c.JSON(http.StatusConflict, map[string]interface{}{
				"error":   "Conflict",
				"message": "The selected IP pool is not assigned to the chosen node. Pick a pool available on that node, or leave the pool empty to use DHCP.",
			})
		case errors.Is(err, service.ErrNoAvailableIPAddress):
			return c.JSON(http.StatusConflict, map[string]interface{}{
				"error":   "Conflict",
				"message": "The IP pool has no free addresses left.",
			})
		case errors.Is(err, service.ErrNoUsablePool), errors.Is(err, service.ErrNoNATPool), errors.Is(err, service.ErrNATPortsExhausted), errors.Is(err, service.ErrNoIPv6Here),
			errors.Is(err, service.ErrNoDedicatedCPUs):
			return c.JSON(http.StatusConflict, map[string]interface{}{
				"error":   "Conflict",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrPoolHasNoBridge):
			return c.JSON(http.StatusUnprocessableEntity, map[string]interface{}{
				"error":   "Unprocessable Entity",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrIPInUseOnNetwork):
			return c.JSON(http.StatusConflict, map[string]interface{}{
				"error":   "Conflict",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrQuotaExceeded):
			return c.JSON(http.StatusForbidden, map[string]interface{}{
				"error":   "Quota Exceeded",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrNodeCapacityExceeded):
			// 503, not 403: the request is permitted, the machine is simply
			// full. Retrying on another node (or after the operator raises the
			// overcommit ratio) is the fix, not a quota change.
			return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{
				"error":   "Node Capacity Exceeded",
				"message": capacityMessage(c, err),
			})
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	response := CreateVMResponse{
		ID:           resp.VM.ID,
		Hostname:     resp.VM.Hostname,
		Status:       string(resp.VM.Status),
		NodeID:       resp.VM.NodeID,
		JobID:        resp.JobID,
		CreatedAt:    resp.VM.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		RootPassword: resp.RootPassword,
	}

	if resp.VM.VNCPort != nil {
		response.VNCPort = *resp.VM.VNCPort
	}
	if req.ProjectID != "" {
		// Checked before the order; the VM exists either way.
		_ = service.SetVMProject(c.Request().Context(), h.service.DB(), resp.VM, req.ProjectID)
	}

	activity := map[string]any{"hostname": resp.VM.Hostname}
	if ownerID != userID {
		activity["account_id"] = ownerID
	}
	h.logVMActivity(c, resp.VM.ID, "vm.create", activity)

	return c.JSON(http.StatusCreated, map[string]interface{}{
		"message": "VM created successfully",
		"data":    response,
	})
}

// ============================================================================
// List VMs
// ============================================================================

// VMListItem represents a VM in the list response
type VMListItem struct {
	ID           string      `json:"id"`
	Hostname     string      `json:"hostname"`
	Status       string      `json:"status"`
	NodeID       string      `json:"node_id"`
	NodeName     string      `json:"node_name"`
	NodeStatus   string      `json:"node_status"`
	UserID       string      `json:"user_id"`
	OSTemplateID string      `json:"os_template_id"`
	Resources    VMResources `json:"resources"`
	// StateUnknown: the node is offline, so Status is only what the panel last
	// saw and must not be shown as the VM's state.
	StateUnknown bool `json:"state_unknown"`
	// Where the VM physically runs. Customers reason in regions, never in nodes,
	// so this is what pairs a VM with the private networks and floating IPs it
	// can actually use.
	RegionID      string `json:"region_id,omitempty"`
	RegionName    string `json:"region_name,omitempty"`
	RegionCountry string `json:"region_country,omitempty"`
	VNCPort       int    `json:"vnc_port,omitempty"`
	Suspended     bool   `json:"suspended"`
	// Tags are the owner's labels; DeleteLock who locked it against deletion.
	Tags       []string `json:"tags"`
	DeleteLock string   `json:"delete_lock"`
	// ProjectID is the project the VM is in within its account.
	ProjectID string `json:"project_id,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// VMResources for list response
type VMResources struct {
	CPU  int `json:"cpu"`
	RAM  int `json:"ram"`
	Disk int `json:"disk"`
}

// ListVMs handles GET /api/vms - List VMs with filtering and pagination
func (h *VMHandler) ListVMs(c echo.Context) error {
	// Parse query parameters
	status := c.QueryParam("status")
	nodeID := c.QueryParam("node_id")
	userID := c.QueryParam("user_id")
	search := c.QueryParam("search")
	limitStr := c.QueryParam("limit")
	offsetStr := c.QueryParam("offset")
	pageStr := c.QueryParam("page")
	pageSizeStr := c.QueryParam("page_size")

	var limit, offset int
	if limitStr != "" {
		limit, _ = strconv.Atoi(limitStr)
	}
	if offsetStr != "" {
		offset, _ = strconv.Atoi(offsetStr)
	}

	// Support page/page_size params from frontend
	if pageStr != "" && pageSizeStr != "" {
		page, _ := strconv.Atoi(pageStr)
		pageSize, _ := strconv.Atoi(pageSizeStr)
		if page < 1 {
			page = 1
		}
		if pageSize > 0 {
			limit = pageSize
			offset = (page - 1) * pageSize
		}
	}

	// Build request
	listReq := &service.ListVMsRequest{
		Limit:  limit,
		Offset: offset,
	}

	if status != "" {
		listReq.Status = models.VMStatus(status)
	}
	if nodeID != "" {
		listReq.NodeID = nodeID
	}
	if search != "" {
		listReq.Search = search
	}
	listReq.Tag = c.QueryParam("tag")
	listReq.ProjectID = c.QueryParam("project_id")
	// Tenant isolation: a non-admin caller may only ever see their own VMs and
	// those their team memberships cover, so the scope is forced and any
	// client-supplied user_id ignored (it would otherwise let them enumerate
	// other tenants' VMs); account_id narrows to one account they are in.
	// Admins may filter by any user_id, or omit it to list all VMs.
	if userCtx, ok := middleware.GetUserContext(c); ok && userCtx.Role != models.RoleAdmin {
		scope := service.CustomerVMScope(c.Request().Context(), h.service.DB(), userCtx.ID.String())
		if acct := c.QueryParam("account_id"); acct != "" {
			scope = scope.Only(acct)
		}
		listReq.Access = &scope
	} else if userID != "" {
		listReq.UserID = userID
	}

	// List VMs
	resp, err := h.service.ListVMs(c.Request().Context(), listReq)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]interface{}{
			"error":   "Internal Server Error",
			"message": err.Error(),
		})
	}

	// Build node lookup map so list rows can show whether the owning node is
	// offline/maintenance. VMs are still inventory records even when their node is
	// inactive, but the UI must not present them as operable.
	nodeSummaries := make(map[string]service.NodeSummary)
	if len(resp.VMs) > 0 {
		nodes, _ := h.service.GetNodeSummaries(c.Request().Context())
		nodeSummaries = nodes
	}

	// Map to response format
	items := make([]VMListItem, len(resp.VMs))
	for i, vm := range resp.VMs {
		node := nodeSummaries[vm.NodeID]
		items[i] = VMListItem{
			ProjectID:     derefStr(vm.ProjectID),
			Suspended:     vm.Suspended,
			Tags:          vm.Tags,
			DeleteLock:    vm.DeleteLock,
			RegionID:      vm.RegionID,
			RegionName:    vm.RegionName,
			RegionCountry: vm.RegionCountry,
			ID:            vm.ID,
			Hostname:      vm.Hostname,
			Status:        string(vm.Status),
			NodeID:        vm.NodeID,
			NodeName:      node.Name,
			NodeStatus:    string(node.Status),
			StateUnknown:  node.Status == models.NodeStatusOffline,
			UserID:        vm.UserID,
			OSTemplateID:  vm.OSTemplateID,
			Resources: VMResources{
				CPU:  vm.Resources.CPU,
				RAM:  vm.Resources.RAM,
				Disk: vm.Resources.Disk,
			},
			CreatedAt: vm.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
			UpdatedAt: vm.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		}
		if vm.VNCPort != nil {
			items[i].VNCPort = *vm.VNCPort
		}
	}

	// Calculate page info for frontend
	currentPage := 1
	pageSize := resp.Limit
	if pageSize > 0 {
		currentPage = (resp.Offset / pageSize) + 1
	}
	totalPages := 1
	if resp.Total > 0 && pageSize > 0 {
		totalPages = int((resp.Total + int64(pageSize) - 1) / int64(pageSize))
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"success":    true,
		"message":    "VMs retrieved successfully",
		"data":       items,
		"meta":       PageMeta(currentPage, resp.Limit, resp.Total),
		"total":      resp.Total,
		"page":       currentPage,
		"limit":      resp.Limit,
		"totalPages": totalPages,
		"offset":     resp.Offset,
		"has_more":   resp.HasMore,
	})
}

// ============================================================================
// Get VM Details
// ============================================================================

// VMDetailResponse represents detailed VM information
type VMDetailResponse struct {
	// ProjectID is the project the VM is in within its account.
	ProjectID    string           `json:"project_id,omitempty"`
	ID           string           `json:"id"`
	Hostname     string           `json:"hostname"`
	Status       string           `json:"status"`
	NodeID       string           `json:"node_id"`
	UserID       string           `json:"user_id"`
	OSTemplateID string           `json:"os_template_id"`
	Resources    models.Resources `json:"resources"`
	// Where the VM physically runs. Customers reason in regions, never in nodes.
	RegionID       string `json:"region_id,omitempty"`
	RegionName     string `json:"region_name,omitempty"`
	RegionCountry  string `json:"region_country,omitempty"`
	VNCPort        int    `json:"vnc_port,omitempty"`
	ConsoleEnabled bool   `json:"console_enabled"`
	RescueMode     bool   `json:"rescue_mode"`
	// False while the operator has not chosen a rescue image.
	RescueAvailable bool `json:"rescue_available"`
	// null = not known, "" = no ISO in the drive, otherwise the attached image.
	AttachedISO *string `json:"attached_iso"`
	// AttachedISO2 is the second (drivers) drive, the same way.
	AttachedISO2 *string `json:"attached_iso_2"`
	Suspended    bool    `json:"suspended"`
	// What the VM is sold as. The billing reference itself is for operators;
	// its owner is told only that billing manages the VM, and whether that
	// stops them deleting it.
	PlanID         string                 `json:"plan_id,omitempty"`
	PlanName       string                 `json:"plan_name,omitempty"`
	BillingRef     string                 `json:"billing_ref,omitempty"`
	BillingManaged bool                   `json:"billing_managed"`
	OwnerMayDelete bool                   `json:"owner_may_delete"`
	AgentStatus    map[string]interface{} `json:"agent_status,omitempty"`
	// StateUnknown: the node is offline, so Status is only what the panel last saw.
	NodeStatus   string `json:"node_status,omitempty"`
	StateUnknown bool   `json:"state_unknown"`
	// Routed IPv6 delegated to the VM; all empty when it has none.
	IPv6Prefix  string `json:"ipv6_prefix,omitempty"`
	IPv6Address string `json:"ipv6_address,omitempty"`
	IPv6Gateway string `json:"ipv6_gateway,omitempty"`
	// Network policy: the firewall's default for unmatched inbound traffic,
	// whether outbound mail (port 25) is blocked, and an address change the
	// guest has not taken yet (pending: the node applies it by itself later).
	FirewallDefault     string  `json:"firewall_default"`
	SMTPBlocked         bool    `json:"smtp_blocked"`
	GuestNetworkNote    *string `json:"guest_network_note,omitempty"`
	GuestNetworkPending bool    `json:"guest_network_pending"`
	// CPU and disk caps. The owner sees the VM's own limits; an operator's
	// throttle and whether the node has them are for staff.
	Limits     models.VMLimits  `json:"limits"`
	Throttle   *models.VMLimits `json:"throttle,omitempty"`
	LimitsNote *string          `json:"limits_note,omitempty"`
	// Virtual hardware beyond the VM's size. The host cores a dedicated VM
	// holds, and whether its node has the latest change, are for staff.
	Hardware     models.Hardware `json:"hardware"`
	HardwareNote *string         `json:"hardware_note,omitempty"`
	// RescueKind is how a VM in rescue mode boots: "iso" or "image" (the
	// built-in rescue system).
	RescueKind string `json:"rescue_kind"`
	// DeleteLock is who locked the VM against deletion and reinstall ("",
	// "owner" or "staff"); Tags are the owner's labels.
	DeleteLock string   `json:"delete_lock"`
	Tags       []string `json:"tags"`
	CreatedAt  string   `json:"created_at"`
	UpdatedAt  string   `json:"updated_at"`
}

// GetVM handles GET /api/vms/:id - Get VM details and status
func (h *VMHandler) GetVM(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVM(c, id) {
		return nil
	}

	// Check if we should include agent status
	includeAgent := c.QueryParam("include_status") == "true"

	// Get VM
	vm, err := h.service.GetVM(c.Request().Context(), id, includeAgent)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	resp := VMDetailResponse{
		RegionID:        vm.VM.RegionID,
		RegionName:      vm.VM.RegionName,
		RegionCountry:   vm.VM.RegionCountry,
		ID:              vm.VM.ID,
		Hostname:        vm.VM.Hostname,
		Status:          string(vm.VM.Status),
		NodeID:          vm.VM.NodeID,
		UserID:          vm.VM.UserID,
		ProjectID:       derefStr(vm.VM.ProjectID),
		OSTemplateID:    vm.VM.OSTemplateID,
		Resources:       vm.VM.Resources,
		ConsoleEnabled:  vm.VM.ConsoleEnabled,
		RescueMode:      vm.VM.RescueMode,
		RescueAvailable: h.service.RescueAvailable(c.Request().Context()),
		AttachedISO:     vm.VM.AttachedISO,
		Suspended:       vm.VM.Suspended,
		DeleteLock:      vm.VM.DeleteLock,
		Tags:            vm.VM.Tags,
		CreatedAt:       vm.VM.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		UpdatedAt:       vm.VM.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),

		FirewallDefault:     vm.VM.FirewallDefault,
		SMTPBlocked:         vm.VM.SMTPBlocked,
		GuestNetworkNote:    vm.VM.GuestNetworkNote,
		GuestNetworkPending: vm.VM.GuestNetworkPending,
		Limits:              vm.VM.Limits,
		Hardware:            vm.VM.Hardware,
		RescueKind:          vm.VM.RescueKind,
	}
	if vm.VM.RescueMode && resp.RescueKind == "" {
		resp.RescueKind = models.RescueKindISO
	}
	if !isClientRole(c) {
		resp.Throttle, resp.LimitsNote = vm.VM.Throttle, vm.VM.LimitsNote
		resp.HardwareNote = vm.VM.HardwareNote
	} else {
		resp.Hardware.PinnedCPUs = ""
	}
	if resp.FirewallDefault == "" {
		resp.FirewallDefault = models.FirewallDefaultDrop
	}

	resp.AttachedISO2 = h.service.AttachedISO2(c.Request().Context(), vm.VM.ID)
	if vm.Node != nil {
		resp.NodeStatus = string(vm.Node.Status)
		resp.StateUnknown = vm.Node.Status == models.NodeStatusOffline
	}
	if vm.VM.VNCPort != nil {
		resp.VNCPort = *vm.VM.VNCPort
	}
	resp.BillingManaged = vm.VM.BillingManaged()
	// For a customer, whether they may delete it (a team member's role decides
	// too); staff see what the owner may do.
	deleter := vm.VM.UserID
	if u, ok := middleware.GetUserContext(c); ok && u.Role != models.RoleAdmin {
		deleter = u.ID.String()
	}
	resp.OwnerMayDelete = h.service.OwnerMayDelete(c.Request().Context(), vm.VM, deleter) == nil
	if vm.VM.PlanID != nil {
		resp.PlanID = *vm.VM.PlanID
		if plan, perr := h.service.GetPlan(c.Request().Context(), resp.PlanID); perr == nil {
			resp.PlanName = plan.Name
		}
	}
	if resp.BillingManaged && !isClientRole(c) {
		resp.BillingRef = *vm.VM.BillingRef
	}
	if vm.IPv6 != nil {
		resp.IPv6Prefix = vm.IPv6.Prefix
		resp.IPv6Address = vm.IPv6.Address
		resp.IPv6Gateway = vm.IPv6.Gateway
	}

	// Include agent status if available
	if vm.Status != nil {
		resp.AgentStatus = map[string]interface{}{
			"state":        vm.Status.State.String(),
			"uptime":       vm.Status.UptimeSeconds,
			"pid":          vm.Status.Pid,
			"ip_addresses": vm.Status.IpAddresses,
			"vnc_port":     vm.Status.VncPort,
		}
		if vm.Status.CurrentResources != nil {
			resp.AgentStatus["resources"] = map[string]interface{}{
				"cpu_percent":      vm.Status.CurrentResources.CpuPercent,
				"memory_used_mb":   vm.Status.CurrentResources.MemoryUsedMb,
				"memory_total_mb":  vm.Status.CurrentResources.MemoryTotalMb,
				"disk_read_bytes":  vm.Status.CurrentResources.DiskReadBytes,
				"disk_write_bytes": vm.Status.CurrentResources.DiskWriteBytes,
			}
		}
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "VM retrieved successfully",
		"data":    resp,
	})
}

// ============================================================================
// Update VM
// ============================================================================

// UpdateVMRequest represents a request to update a VM
type UpdateVMRequest struct {
	Hostname  string            `json:"hostname,omitempty"`
	Resources *models.Resources `json:"resources,omitempty"`
	UserID    string            `json:"user_id,omitempty"`
	// PlanID and BillingRef record what the VM is sold as (admin-only). Absent
	// leaves one as it is; "" clears it. Neither changes the VM itself.
	PlanID     *string `json:"plan_id,omitempty"`
	BillingRef *string `json:"billing_ref,omitempty"`
}

// UpdateVM handles PUT /api/vms/:id - Update VM hostname and resources
func (h *VMHandler) UpdateVM(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVM(c, id) {
		return nil
	}

	var req UpdateVMRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "Invalid request body",
		})
	}

	// Build update request
	updateReq := &service.UpdateVMRequest{
		VMID: id,
	}
	if req.Hostname != "" {
		updateReq.Hostname = req.Hostname
	}
	userCtx, hasUser := c.Get("user").(*middleware.UserContext)
	isAdmin := hasUser && userCtx.Role == models.RoleAdmin
	// A billing role reaches this route for the plan and billing reference only.
	if !userCtx.Can("vm:update") && (req.Hostname != "" || req.Resources != nil || req.UserID != "") {
		return c.JSON(http.StatusForbidden, map[string]interface{}{
			"error": "Forbidden", "message": "Your role may change only a VM's plan and billing reference",
		})
	}

	if req.Resources != nil {
		// Resizing is admin-only. Ownership reassignment below was already
		// gated, but resources were not: a customer holding vm:update on their
		// own machine — which they must, to rename it — could PUT themselves
		// more vCPU, RAM and disk than they pay for, and the plan and quota
		// accounting would never see it.
		if !isAdmin {
			return c.JSON(http.StatusForbidden, map[string]interface{}{
				"error":   "Forbidden",
				"message": "Only administrators can change a VM's resources",
			})
		}
		updateReq.Resources = req.Resources
	}
	if req.UserID != "" {
		// Owner reassignment is admin-only.
		if !isAdmin {
			return c.JSON(http.StatusForbidden, map[string]interface{}{
				"error": "Forbidden", "message": "Only admins can reassign VM ownership",
			})
		}
		updateReq.UserID = req.UserID
	}
	if req.PlanID != nil || req.BillingRef != nil {
		if !isAdmin || !userCtx.Can("billing:update") {
			return c.JSON(http.StatusForbidden, map[string]interface{}{
				"error": "Forbidden", "message": "Only administrators can change a VM's plan or billing reference",
			})
		}
		if req.BillingRef != nil {
			trimmed := strings.TrimSpace(*req.BillingRef)
			req.BillingRef = &trimmed
		}
		before, linkErr := h.service.GetVMRecord(c.Request().Context(), id)
		if linkErr == nil {
			_, linkErr = h.service.SetBillingLink(c.Request().Context(), id, req.PlanID, req.BillingRef)
		}
		switch {
		case errors.Is(linkErr, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		case errors.Is(linkErr, service.ErrPlanNotFound):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "Plan not found"})
		case errors.Is(linkErr, service.ErrInvalidResources):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": linkErr.Error()})
		case linkErr != nil:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{"error": "Internal Server Error", "message": linkErr.Error()})
		}
		// The reference decides which billing service may act on the VM and
		// whether its owner may delete it: who changed it is on record.
		details := map[string]any{"hostname": before.Hostname}
		if req.PlanID != nil {
			details["plan_id"], details["previous_plan_id"] = *req.PlanID, derefStr(before.PlanID)
		}
		if req.BillingRef != nil {
			details["billing_ref"], details["previous_billing_ref"] = *req.BillingRef, derefStr(before.BillingRef)
		}
		h.logVMActivity(c, id, "vm.billing_link", details)
	}

	// Update VM
	vm, err := h.service.UpdateVM(c.Request().Context(), updateReq)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		case errors.Is(err, service.ErrHostnameExists):
			return c.JSON(http.StatusConflict, map[string]interface{}{
				"error":   "Conflict",
				"message": "Hostname already exists",
			})
		case errors.Is(err, service.ErrTargetUserNotFound):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error":   "Bad Request",
				"message": "Target user not found",
			})
		case errors.Is(err, service.ErrVMCannotBeModified):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error":   "Bad Request",
				"message": "VM must be stopped to modify resources",
			})
		case vmBusy(err):
			return vmMoving(c, err)
		case errors.Is(err, service.ErrNoDedicatedCPUs):
			return c.JSON(http.StatusConflict, map[string]interface{}{"error": "Conflict", "message": err.Error()})
		case errors.Is(err, service.ErrInvalidResources):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error":   "Bad Request",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrQuotaExceeded):
			return c.JSON(http.StatusForbidden, map[string]interface{}{
				"error":   "Quota Exceeded",
				"message": err.Error(),
			})
		case errors.Is(err, service.ErrNodeCapacityExceeded):
			// 503, not 403: the request is permitted, the machine is simply
			// full. Retrying on another node (or after the operator raises the
			// overcommit ratio) is the fix, not a quota change.
			return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{
				"error":   "Node Capacity Exceeded",
				"message": capacityMessage(c, err),
			})
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	// A resize changes what the customer is paying for and is applied
	// asynchronously, so record who asked for it and what changed. Other
	// lifecycle actions already log; this path did not.
	if req.Resources != nil {
		h.logVMActivity(c, id, "vm.resize", map[string]interface{}{
			"hostname": vm.Hostname,
			"cpu":      vm.Resources.CPU,
			"ram_mb":   vm.Resources.RAM,
			"disk_gb":  vm.Resources.Disk,
		})
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "VM updated successfully",
		"data": map[string]interface{}{
			"id":         vm.ID,
			"hostname":   vm.Hostname,
			"status":     string(vm.Status),
			"resources":  vm.Resources,
			"updated_at": vm.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		},
	})
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ============================================================================
// Delete VM
// ============================================================================

// DeleteVM handles DELETE /api/vms/:id - Delete a VM
// GetVMOperation returns the latest tracked multi-step operation for a VM (e.g.
// a delete: destroy on host → release IP/network → remove records) so the UI can
// show progress and whether it actually succeeded. Returns {data: null} when the
// VM has no tracked operation.
func (h *VMHandler) GetVMOperation(c echo.Context) error {
	id := c.Param("id")
	if !h.authorizeVM(c, id) {
		return nil
	}
	op, err := h.service.GetLatestVMOperation(c.Request().Context(), id)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]interface{}{
			"error":   "Internal Server Error",
			"message": err.Error(),
		})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"data": op})
}

func (h *VMHandler) DeleteVM(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVMOwner(c, id) {
		return nil
	}

	// Capture the hostname before the VM is gone so the audit entry is readable.
	deletedHostname := h.vmHostname(c, id)

	// An operator deletes any VM; an owner only what the service layer's rule
	// for owners allows.
	var err error
	// Removing an imported VM's own logical volumes too is storage an operator
	// deletes on purpose, so it needs the right to delete storage.
	removeImported := c.QueryParam("delete_imported_volumes") == "true"
	if userCtx, ok := middleware.GetUserContext(c); ok && userCtx.Role != models.RoleAdmin {
		removeImported = false // an owner's delete never takes them
		err = h.service.DeleteVMByOwner(c.Request().Context(), id, userCtx.ID.String())
	} else if removeImported && (!ok || !userCtx.Can("storage:delete")) {
		return c.JSON(http.StatusForbidden, map[string]interface{}{
			"error":   "Forbidden",
			"message": "Deleting an imported VM's volumes needs the permission to delete storage.",
		})
	} else {
		err = h.service.DeleteVMWithVolumes(c.Request().Context(), id, removeImported)
	}
	if err != nil {
		switch {
		case errors.Is(err, service.ErrBillingManaged):
			return c.JSON(http.StatusForbidden, map[string]interface{}{
				"error":   "Forbidden",
				"code":    "billing_managed",
				"message": "This server is managed by your billing account. Cancel the service there to remove it.",
			})
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		case vmBusy(err):
			return vmMoving(c, err)
		case errors.Is(err, service.ErrVMDeleteLocked):
			return vmDeleteLocked(c, err)
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	details := map[string]any{"hostname": deletedHostname}
	if removeImported {
		details["delete_imported_volumes"] = true
	}
	h.logVMActivity(c, id, "vm.delete", details)

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "VM deletion initiated",
	})
}

// ============================================================================
// VM Lifecycle Operations
// ============================================================================

// LifecycleRequest represents a request for VM lifecycle operations
type LifecycleRequest struct {
	Async      bool   `json:"async,omitempty"`
	TemplateID string `json:"template_id,omitempty"`
}

// LifecycleResponse represents the response from a lifecycle operation
type LifecycleResponse struct {
	VMID     string `json:"vm_id"`
	Command  string `json:"command"`
	Success  bool   `json:"success"`
	Message  string `json:"message,omitempty"`
	NewState string `json:"new_state,omitempty"`
	JobID    int64  `json:"job_id,omitempty"`
}

// StartVM handles POST /api/vms/:id/start - Start a VM
func (h *VMHandler) StartVM(c echo.Context) error {
	return h.handleLifecycleCommand(c, service.LifecycleStart)
}

// StopVM handles POST /api/vms/:id/stop - Stop a VM gracefully
func (h *VMHandler) StopVM(c echo.Context) error {
	return h.handleLifecycleCommand(c, service.LifecycleStop)
}

// ForceStopVM handles POST /api/vms/:id/force-stop - Force stop a VM
func (h *VMHandler) ForceStopVM(c echo.Context) error {
	return h.handleLifecycleCommand(c, service.LifecycleForceStop)
}

// RestartVM handles POST /api/vms/:id/restart - Restart a VM
func (h *VMHandler) RestartVM(c echo.Context) error {
	return h.handleLifecycleCommand(c, service.LifecycleRestart)
}

// SuspendVM handles POST /api/vms/:id/suspend - Pause a VM (keep in memory)
func (h *VMHandler) SuspendVM(c echo.Context) error {
	return h.handleLifecycleCommand(c, service.LifecycleSuspend)
}

// UnsuspendVM handles POST /api/vms/:id/unsuspend - Resume a paused VM
func (h *VMHandler) UnsuspendVM(c echo.Context) error {
	return h.handleLifecycleCommand(c, service.LifecycleUnsuspend)
}

// handleLifecycleCommand handles lifecycle commands with common logic
func (h *VMHandler) handleLifecycleCommand(c echo.Context, command service.LifecycleCommand) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVMChange(c, id) {
		return nil
	}
	// Pausing and resuming are how the provider suspends service (billing, an
	// exhausted quota, abuse). A customer has no use for either.
	if isClientRole(c) && (command == service.LifecycleSuspend || command == service.LifecycleUnsuspend) {
		return c.JSON(http.StatusForbidden, map[string]interface{}{
			"error":   "Forbidden",
			"message": "Only an administrator can suspend or unsuspend a VM",
		})
	}

	// Suspension is a service state, not a pause: the VM is powered off and
	// flagged, and it works on a VM that is already off.
	if command == service.LifecycleSuspend || command == service.LifecycleUnsuspend {
		var err error
		if command == service.LifecycleSuspend {
			err = h.service.SuspendVM(c.Request().Context(), id)
		} else {
			err = h.service.UnsuspendVM(c.Request().Context(), id)
		}
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		}
		if vmBusy(err) {
			return vmMoving(c, err)
		}
		if err != nil {
			return c.JSON(http.StatusBadGateway, map[string]interface{}{"error": "Bad Gateway", "message": err.Error()})
		}
		return c.JSON(http.StatusOK, map[string]interface{}{"message": "VM " + string(command) + "ed"})
	}

	var req LifecycleRequest
	if err := c.Bind(&req); err != nil {
		// Body is optional, ignore errors
	}

	// Execute lifecycle command
	lifecycleReq := &service.LifecycleRequest{
		VMID:    id,
		Command: command,
		Async:   req.Async,
	}

	resp, err := h.service.ExecuteLifecycleCommand(c.Request().Context(), lifecycleReq)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		case errors.Is(err, service.ErrVMLifecycleFailed), errors.Is(err, service.ErrVMNodeInactive):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error":   "Bad Request",
				"message": err.Error(),
			})
		case vmBusy(err):
			return vmMoving(c, err)
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	h.logVMActivity(c, id, "vm."+string(command), map[string]any{
		"new_state": resp.NewState,
		"hostname":  h.vmHostname(c, id),
	})

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "Lifecycle command executed",
		"data": LifecycleResponse{
			VMID:     resp.VMID,
			Command:  resp.Command,
			Success:  resp.Success,
			Message:  resp.Message,
			NewState: resp.NewState,
			JobID:    resp.JobID,
		},
	})
}

// ============================================================================
// Rebuild VM
// ============================================================================

// RebuildVMRequest represents a request to rebuild a VM
type RebuildVMRequest struct {
	TemplateID string `json:"template_id,omitempty"`
	PreserveIP bool   `json:"preserve_ip,omitempty"`
	// Password sets the rebuilt guest's root password. RegeneratePassword asks
	// the server to generate one (returned once in the response).
	Password           string `json:"password,omitempty"`
	RegeneratePassword bool   `json:"regenerate_password,omitempty"`
	// SSHKeyIDs are the user's saved SSH keys to inject into the rebuilt guest.
	SSHKeyIDs []string `json:"ssh_key_ids,omitempty"`
}

// RebuildVMResponse represents the response after rebuilding a VM
type RebuildVMResponse struct {
	VMID    string `json:"vm_id"`
	Status  string `json:"status"`
	JobID   int64  `json:"job_id"`
	Message string `json:"message,omitempty"`
	// RootPassword is present only when a password was generated for this rebuild.
	RootPassword string `json:"root_password,omitempty"`
}

// RebuildVM handles POST /api/vms/:id/rebuild - Rebuild a VM (reinstall OS)
func (h *VMHandler) RebuildVM(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVMChange(c, id) {
		return nil
	}

	var req RebuildVMRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "Invalid request body",
		})
	}

	// Resolve the selected SSH keys to authorized_keys lines (ownership-enforced).
	var sshPublicKeys []string
	if len(req.SSHKeyIDs) > 0 && h.sshKeyService != nil {
		if user, ok := middleware.GetUserContext(c); ok {
			owner, _ := h.service.GetVMOwner(c.Request().Context(), id)
			keys, kerr := h.resolveSSHKeys(c.Request().Context(), req.SSHKeyIDs, user.ID.String(), owner)
			if kerr != nil {
				return c.JSON(http.StatusInternalServerError, map[string]interface{}{
					"error":   "Internal Server Error",
					"message": "failed to resolve SSH keys: " + kerr.Error(),
				})
			}
			sshPublicKeys = keys
		}
	}

	// Rebuild VM
	rebuildReq := &service.RebuildVMRequest{
		VMID:               id,
		TemplateID:         req.TemplateID,
		PreserveIP:         req.PreserveIP,
		Password:           req.Password,
		RegeneratePassword: req.RegeneratePassword,
		SSHPublicKeys:      sshPublicKeys,
		ByCustomer:         isClientRole(c),
	}
	// Same rule as create: a reinstalled VM always has a root password its
	// owner has been shown, with or without SSH keys.
	if req.Password == "" {
		rebuildReq.RegeneratePassword = true
	}

	resp, err := h.service.RebuildVM(c.Request().Context(), rebuildReq)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		case errors.Is(err, service.ErrTemplateNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "OS template not found",
			})
		case errors.Is(err, service.ErrTemplateNotOffered):
			return templateNotOffered(c)
		case vmBusy(err):
			return vmMoving(c, err)
		case errors.Is(err, service.ErrRebuildNotPossible):
			return c.JSON(http.StatusBadRequest, map[string]interface{}{
				"error":   "Bad Request",
				"message": strings.TrimPrefix(err.Error(), service.ErrRebuildNotPossible.Error()+": "),
			})
		case errors.Is(err, service.ErrVMDeleteLocked):
			return vmDeleteLocked(c, err)
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	h.logVMActivity(c, id, "vm.rebuild", map[string]any{"hostname": h.vmHostname(c, id)})

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "VM rebuild initiated",
		"data": RebuildVMResponse{
			VMID:         resp.VMID,
			Status:       resp.Status,
			JobID:        resp.JobID,
			Message:      resp.Message,
			RootPassword: resp.RootPassword,
		},
	})
}

// CloneVM handles POST /api/vms/:id/clone - clone an existing (stopped) VM.
func (h *VMHandler) CloneVM(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}
	if !h.authorizeVM(c, id) {
		return nil
	}
	if isClientRole(c) && !h.service.SelfServiceAllowed(c.Request().Context(), service.SelfServiceClone) {
		return selfServiceDisabled(c, "Cloning a server")
	}
	var req struct {
		Hostname   string `json:"hostname"`
		DestNodeID string `json:"dest_node_id"`
	}
	_ = c.Bind(&req) // both optional (hostname → "<source>-clone", node → source's)

	// Gate-1: clients may not choose a destination node for a clone; the VM is
	// cloned onto the source's node (or auto-placement). Reject before the
	// service runs. Admins pass through unchanged.
	if isClientRole(c) && req.DestNodeID != "" {
		return clientNetworkSelectionDenied(c)
	}

	resp, err := h.service.CloneVM(c.Request().Context(), &service.CloneVMRequest{SourceVMID: id, Hostname: req.Hostname, DestNodeID: req.DestNodeID, ByCustomer: isClientRole(c)})
	if err != nil {
		switch {
		case errors.Is(err, service.ErrTemplateNotOffered):
			return templateNotOffered(c)
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		case errors.Is(err, service.ErrTemplateNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "OS template not found"})
		case errors.Is(err, service.ErrQuotaExceeded):
			return c.JSON(http.StatusForbidden, map[string]interface{}{"error": "Quota Exceeded", "message": err.Error()})
		case errors.Is(err, service.ErrNodeCapacityExceeded):
			return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{"error": "Node Capacity Exceeded", "message": capacityMessage(c, err)})
		case vmBusy(err):
			return vmMoving(c, err)
		default:
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
		}
	}

	return c.JSON(http.StatusCreated, map[string]interface{}{
		"message": "VM clone initiated",
		"data": map[string]interface{}{
			"vm":     resp.VM,
			"job_id": resp.JobID,
			"status": resp.Status,
		},
	})
}

// capacityMessage says why a node refused: in full to staff, and without the
// node's pool names and free space to a customer.
func capacityMessage(c echo.Context, err error) string {
	if isClientRole(c) {
		return "There is no room for this on the server's node right now. Contact support."
	}
	return err.Error()
}

// ListVMDisks handles GET /api/vms/:id/disks - list extra data disks.
func (h *VMHandler) ListVMDisks(c echo.Context) error {
	if !h.authorizeVM(c, c.Param("id")) {
		return nil
	}
	disks, err := h.service.ListDisks(c.Request().Context(), c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]interface{}{"error": "Internal Server Error", "message": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"success": true, "data": disks})
}

// AttachVMDisk handles POST /api/vms/:id/disks - provision + attach a data disk.
func (h *VMHandler) AttachVMDisk(c echo.Context) error {
	if !h.authorizeVM(c, c.Param("id")) {
		return nil
	}
	if isClientRole(c) && !h.service.SelfServiceAllowed(c.Request().Context(), service.SelfServiceExtraDisk) {
		return selfServiceDisabled(c, "Adding a disk")
	}
	var req struct {
		SizeGB int `json:"size_gb"`
	}
	if err := c.Bind(&req); err != nil || req.SizeGB <= 0 {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "size_gb must be a positive integer"})
	}
	disk, err := h.service.AttachDisk(c.Request().Context(), c.Param("id"), req.SizeGB)
	if err != nil {
		if refusedByAccount(c, err) {
			return nil
		}
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		}
		if errors.Is(err, service.ErrNodeCapacityExceeded) {
			return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{"error": "Node Capacity Exceeded", "message": capacityMessage(c, err)})
		}
		// Disk admission rejection is a client-side quota condition, not a server
		// fault: map it to 400 without leaking policy/cap detail or a generic 500.
		if errors.Is(err, service.ErrDiskQuotaExceeded) || errors.Is(err, service.ErrQuotaExceeded) {
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "Disk quota exceeded"})
		}
		if vmBusy(err) {
			return vmMoving(c, err)
		}
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
	}
	return c.JSON(http.StatusCreated, map[string]interface{}{"success": true, "data": disk})
}

// DetachVMDisk handles DELETE /api/vms/:id/disks/:device?delete_volume=true.
func (h *VMHandler) DetachVMDisk(c echo.Context) error {
	if !h.authorizeVM(c, c.Param("id")) {
		return nil
	}
	deleteVolume := c.QueryParam("delete_volume") == "true"
	err := h.service.DetachDisk(c.Request().Context(), c.Param("id"), c.Param("device"), deleteVolume)
	if err != nil {
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		}
		if vmBusy(err) {
			return vmMoving(c, err)
		}
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"success": true, "message": "Disk detached"})
}

// ============================================================================
// VNC Operations
// ============================================================================

// VNCConfigResponse represents VNC connection details.
//
// The WebSocket endpoint is returned as a relative, token-bearing path
// (ws_path) that stays same-origin. The browser derives the absolute
// ws:// or wss:// URL from window.location so the internal panel host
// (e.g. panel:8080) is never exposed to the client bundle. No absolute
// panel WebSocket URL is emitted here.
type VNCConfigResponse struct {
	VMID     string `json:"vm_id"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Password string `json:"password,omitempty"`
	WSPath   string `json:"ws_path,omitempty"`
}

// vncWSPathPrefix is the same-origin relative path the browser turns into an
// absolute ws:// or wss:// URL. The token query value is always escaped.
const vncWSPathPrefix = "/ws/vnc"

// buildVNCWSPath returns a relative, token-bearing WebSocket path. It never
// includes a scheme or host, so the internal panel host cannot leak to the
// client. The token is URL-escaped to keep the query string well-formed.
func buildVNCWSPath(token string) string {
	return vncWSPathPrefix + "?token=" + url.QueryEscape(token)
}

// GetVNCConfig handles GET /api/vms/:id/vnc - Get VNC configuration
func (h *VMHandler) GetVNCConfig(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	// The console is control of the guest, not a view of it.
	if !h.authorizeVMOwner(c, id) {
		return nil
	}

	// Get user ID from context (RequireAuth stores the user under the "user" key).
	userID := "system"
	if userCtx, ok := middleware.GetUserContext(c); ok {
		userID = userCtx.ID.String()
	}

	// The caller is the VM owner (or an admin), verified above, so it is safe to
	// include the VNC password in the response.
	includePassword := true

	// Get VNC config (host + port from DB). Bounded so a slow/unreachable agent
	// or QEMU monitor can't leave the browser stuck on "Connecting..." forever.
	ctx, cancel := context.WithTimeout(c.Request().Context(), 10*time.Second)
	defer cancel()
	vncConfig, err := h.service.GetVNCConfig(ctx, id, includePassword)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		case errors.Is(err, service.ErrConsoleDisabled):
			return c.JSON(http.StatusForbidden, map[string]interface{}{
				"error":   "Forbidden",
				"message": "The console is turned off for this VM",
			})
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	// Generate VNC proxy token with host and port embedded
	var wsPath string
	if h.vncProxy != nil && vncConfig.Host != "" && vncConfig.Port > 0 {
		token, _, err := h.vncProxy.GenerateVNCToken(
			id, userID, "", // nodeID not needed for direct connection
			vncConfig.Host, vncConfig.Port,
			vnc.TokenExpiry,
		)
		if err != nil {
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": fmt.Sprintf("failed to generate VNC token: %v", err),
			})
		}

		// Return a relative, token-bearing path so the browser builds the
		// absolute ws:// or wss:// URL from its own origin. This keeps the
		// WebSocket same-origin (routed via the Next /ws rewrite) and prevents
		// leaking the internal panel host (e.g. panel:8080) to the client.
		// The token is URL-escaped so it cannot break the query string.
		wsPath = buildVNCWSPath(token)
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "VNC configuration retrieved",
		"data": VNCConfigResponse{
			VMID:     vncConfig.VMID,
			Host:     vncConfig.Host,
			Port:     vncConfig.Port,
			Password: vncConfig.Password,
			WSPath:   wsPath,
		},
	})
}

// RefreshVNCPassword handles POST /api/vms/:id/vnc/refresh - Generate new VNC password
func (h *VMHandler) RefreshVNCPassword(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVM(c, id) {
		return nil
	}

	// Generate new password
	vnc, err := h.service.RefreshVNCPassword(c.Request().Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "VNC password refreshed",
		"data": map[string]interface{}{
			"vnc_port":     vnc.Port,
			"vnc_password": vnc.Password,
		},
	})
}

// EnableConsole handles POST /api/vms/:id/console/enable
func (h *VMHandler) EnableConsole(c echo.Context) error { return h.setConsole(c, true) }

// DisableConsole handles POST /api/vms/:id/console/disable
func (h *VMHandler) DisableConsole(c echo.Context) error { return h.setConsole(c, false) }

// RepairConsole handles POST /api/vms/:id/console/repair. It injects a VNC
// graphics device into a domain that lacks one (imported VMs). This
// RESTARTS the VM if it is running, so it is gated behind an explicit confirm.
func (h *VMHandler) RepairConsole(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVM(c, id) {
		return nil
	}

	// Restarting a VM is disruptive — require an explicit confirm flag.
	var body struct {
		Confirm bool `json:"confirm"`
	}
	_ = c.Bind(&body)
	if !body.Confirm && c.QueryParam("confirm") != "true" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Confirmation Required",
			"message": "Repairing the console restarts the VM. Retry with {\"confirm\": true}.",
		})
	}

	vm, err := h.service.RepairConsole(c.Request().Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		}
		return c.JSON(http.StatusInternalServerError, map[string]interface{}{
			"error":   "Internal Server Error",
			"message": err.Error(),
		})
	}

	port := 0
	if vm.VNCPort != nil {
		port = *vm.VNCPort
	}
	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "Console repaired (VNC enabled); the VM was restarted if it was running",
		"data": map[string]interface{}{
			"console_enabled": vm.ConsoleEnabled,
			"vnc_port":        port,
		},
	})
}

// setConsole toggles VNC console access for a VM.
func (h *VMHandler) setConsole(c echo.Context, enabled bool) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVM(c, id) {
		return nil
	}

	vm, err := h.service.SetConsoleEnabled(c.Request().Context(), id, enabled)
	if err != nil {
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		}
		return c.JSON(http.StatusInternalServerError, map[string]interface{}{
			"error":   "Internal Server Error",
			"message": err.Error(),
		})
	}
	if !enabled && h.vncProxy != nil {
		h.vncProxy.CloseVMConnections(id)
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "Console state updated",
		"data": map[string]interface{}{
			"console_enabled": vm.ConsoleEnabled,
		},
	})
}

// ============================================================================
// Register Routes
// ============================================================================

// ResetPasswordVM handles POST /api/vms/:id/reset-password - Reset guest root password
func (h *VMHandler) ResetPasswordVM(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "VM ID is required"})
	}
	if !h.authorizeVMChange(c, id) {
		return nil
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := c.Bind(&req); err != nil || req.Password == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "password is required"})
	}
	resp, err := h.service.ResetPassword(c.Request().Context(), &service.VMResetPasswordRequest{VMID: id, Password: req.Password})
	if err != nil {
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		}
		if vmBusy(err) {
			return vmMoving(c, err)
		}
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"message": "Password reset enqueued", "data": resp})
}

// isoLookup resolves an ISO URL's host name; a test replaces it.
var isoLookup safefetch.Lookup = net.DefaultResolver.LookupNetIP

// checkISOSource reports whether the operator chose the ISO, and refuses what a
// customer may not mount. The node agent treats anything that is not a URL as a
// path on the node, so customers get http(s) URLs on public addresses only;
// admins keep on-node paths and private mirrors.
//
// The lookup here is an early answer. The node checks every address again as
// it connects, which is what holds against a redirect or a name that resolves
// differently there.
func checkISOSource(c echo.Context, ref string) (operatorSupplied bool, err error) {
	if u, ok := middleware.GetUserContext(c); ok && u.Role == models.RoleAdmin {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), 5*time.Second)
	defer cancel()
	if err := safefetch.CheckResolved(ctx, isoLookup, ref); err != nil {
		reason := strings.TrimPrefix(err.Error(), safefetch.ErrRefused.Error()+": ")
		return false, fmt.Errorf("iso_url must be an http(s) URL on a public address: %s", reason)
	}
	return false, nil
}

// AttachISOVM handles POST /api/vms/:id/iso/attach - Attach a bootable ISO
func (h *VMHandler) AttachISOVM(c echo.Context) error {
	id := c.Param("id")
	if !h.authorizeVMChange(c, id) {
		return nil
	}
	var req struct {
		ISOURL string `json:"iso_url"`
		// ISOID picks one of the ISOs staff publish (customer area settings).
		ISOID string `json:"iso_id"`
		// TemplateID picks an ISO from the ISOs page (uploaded or by address),
		// for a customer only one offered on the VM's plan.
		TemplateID string `json:"template_id"`
		// Drivers puts the drivers ISO staff chose in drive 2.
		Drivers bool `json:"drivers"`
		// Slot is the CD drive: 1 (install, the default) or 2 (drivers).
		Slot int `json:"slot"`
	}
	if err := c.Bind(&req); err != nil || (req.ISOURL == "" && req.ISOID == "" && req.TemplateID == "" && !req.Drivers) {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "iso_id, template_id, drivers or iso_url is required"})
	}
	ctx := c.Request().Context()
	if req.TemplateID != "" || req.Drivers {
		var tmpl *models.OSTemplate
		var err error
		if req.Drivers {
			tmpl, err = service.DriversISOTemplate(ctx, h.service.DB())
			if req.Slot == 0 {
				req.Slot = models.ISOSlotDrivers
			}
		} else {
			tmpl, err = h.service.ISOTemplateFor(ctx, id, req.TemplateID, isClientRole(c))
		}
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
		}
		jobID, err := h.service.AttachISOSlot(ctx, id, service.ISOAttach{Image: tmpl.ImagePath, OperatorSupplied: true,
			Slot: req.Slot, SHA256: tmpl.ChecksumSHA256, WhileRunning: true})
		if err != nil {
			return attachISOError(c, err)
		}
		return c.JSON(http.StatusOK, map[string]interface{}{"message": "ISO attach enqueued", "data": map[string]interface{}{"job_id": jobID, "status": "pending"}})
	}
	portal := service.LoadPortalSettings(ctx, h.service.DB())
	var operatorSupplied bool
	if req.ISOID != "" {
		iso, ok := portal.ISO(req.ISOID)
		if !ok {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "That ISO is no longer offered"})
		}
		// Staff chose the address, so it is treated as theirs.
		req.ISOURL, operatorSupplied = iso.URL, true
	} else {
		if isClientRole(c) && !portal.ISOURLsAllowed() {
			return c.JSON(http.StatusForbidden, map[string]interface{}{"error": "Forbidden", "code": "iso_url_not_allowed",
				"message": "Mounting an ISO from your own address is not offered here. Pick one from the list, or contact support."})
		}
		var err error
		if operatorSupplied, err = checkISOSource(c, req.ISOURL); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
		}
	}
	jobID, err := h.service.AttachISOSlot(ctx, id, service.ISOAttach{Image: req.ISOURL, OperatorSupplied: operatorSupplied, Slot: req.Slot, WhileRunning: true})
	if err != nil {
		return attachISOError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"message": "ISO attach enqueued", "data": map[string]interface{}{"job_id": jobID, "status": "pending"}})
}

func attachISOError(c echo.Context, err error) error {
	if errors.Is(err, service.ErrVMNotFound) {
		return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
	}
	if errors.Is(err, service.ErrVMMigrating) {
		return vmMoving(c, err)
	}
	return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
}

// DetachISOVM handles POST /api/vms/:id/iso/detach - Detach the install/rescue ISO
func (h *VMHandler) DetachISOVM(c echo.Context) error {
	id := c.Param("id")
	if !h.authorizeVMChange(c, id) {
		return nil
	}
	var req struct {
		// Slot is the CD drive to empty: 1 (install, the default) or 2.
		Slot int `json:"slot"`
	}
	_ = c.Bind(&req)
	jobID, err := h.service.DetachISOSlot(c.Request().Context(), id, req.Slot)
	if err != nil {
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		}
		if errors.Is(err, service.ErrVMMigrating) {
			return vmMoving(c, err)
		}
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"message": "ISO detach enqueued", "data": map[string]interface{}{"job_id": jobID, "status": "pending"}})
}

// RescueVM handles POST /api/vms/:id/rescue. Body, all optional: {iso_url,
// mode, ssh_key_ids}. Without an ISO URL it boots the built-in rescue system
// when one is set and the VM's node can run it (mode "iso" asks for the rescue
// ISO instead), else the rescue ISO from System settings (else RESCUE_ISO_URL).
func (h *VMHandler) RescueVM(c echo.Context) error {
	id := c.Param("id")
	if !h.authorizeVMChange(c, id) {
		return nil
	}
	var req struct {
		ISOURL string `json:"iso_url"`
		// Mode is "image" (the built-in rescue system), "iso", or "" for the
		// built-in system when it can be used.
		Mode      string   `json:"mode"`
		SSHKeyIDs []string `json:"ssh_key_ids"`
	}
	_ = c.Bind(&req) // body is optional
	if req.ISOURL == "" && (req.Mode == "image" || (req.Mode == "" && h.service.BuiltinRescueUsable(c.Request().Context(), id))) {
		var keys []string
		if len(req.SSHKeyIDs) > 0 && h.sshKeyService != nil {
			if user, ok := middleware.GetUserContext(c); ok {
				var kerr error
				owner, _ := h.service.GetVMOwner(c.Request().Context(), id)
				if keys, kerr = h.resolveSSHKeys(c.Request().Context(), req.SSHKeyIDs, user.ID.String(), owner); kerr != nil {
					return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": "failed to resolve SSH keys: " + kerr.Error()})
				}
			}
		}
		res, err := h.service.RescueVMBuiltin(c.Request().Context(), id, keys)
		if err != nil {
			if errors.Is(err, service.ErrVMNotFound) {
				return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
			}
			if vmBusy(err) {
				return vmMoving(c, err)
			}
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
		}
		return c.JSON(http.StatusOK, map[string]interface{}{
			"message": "The rescue system is being prepared; start the VM once the job finishes and sign in with the password shown, which is not shown again",
			"data":    res,
		})
	}
	// An empty iso_url means the operator's rescue ISO; the service marks that one.
	operatorSupplied := false
	if req.ISOURL != "" {
		var err error
		if operatorSupplied, err = checkISOSource(c, req.ISOURL); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
		}
	}
	jobID, err := h.service.RescueVM(c.Request().Context(), id, req.ISOURL, operatorSupplied)
	if err != nil {
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		}
		if vmBusy(err) {
			return vmMoving(c, err)
		}
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "Rescue ISO attached — start the VM to boot into rescue",
		"data":    map[string]interface{}{"job_id": jobID, "status": "pending", "kind": models.RescueKindISO},
	})
}

// UnrescueVM handles POST /api/vms/:id/unrescue - Detach the rescue ISO.
func (h *VMHandler) UnrescueVM(c echo.Context) error {
	id := c.Param("id")
	if !h.authorizeVMChange(c, id) {
		return nil
	}
	jobID, err := h.service.UnrescueVM(c.Request().Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrVMNotFound) {
			return c.JSON(http.StatusNotFound, map[string]interface{}{"error": "Not Found", "message": "VM not found"})
		}
		if vmBusy(err) {
			return vmMoving(c, err)
		}
		return c.JSON(http.StatusBadRequest, map[string]interface{}{"error": "Bad Request", "message": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "Leaving rescue mode — start the VM to boot from its own disk",
		"data":    map[string]interface{}{"job_id": jobID, "status": "pending"},
	})
}

// RegisterVMRoutes registers all VM routes with the Echo router
func RegisterVMRoutes(e *echo.Echo, handler *VMHandler, db *gorm.DB) {
	// Wire the audit repo so lifecycle actions are recorded to audit_logs and the
	// activity endpoint can read them back.
	if handler.audit == nil {
		handler.audit = repository.NewAuditRepository(db)
	}

	// Create VM routes group
	vms := e.Group("/api/v1/vms")

	// Apply authentication middleware (DB-backed so user existence/state/IP
	// whitelist are validated, not just JWT signature)
	vms.Use(middleware.RequireAuth(db))

	// Apply permission middleware for VM management
	vms.Use(middleware.RequirePermission("vm:read"))

	// List VMs - requires vm:read
	vms.GET("", handler.ListVMs)

	// Get VM details - requires vm:read
	vms.GET("/:id", handler.GetVM)

	// Create VM - requires vm:create
	vms.POST("", handler.CreateVM, middleware.RequirePermission("vm:create"))

	// Update VM - requires vm:update
	vms.PUT("/:id", handler.UpdateVM, middleware.RequireAnyPermission("vm:update", "billing:update"))

	// Delete VM - requires vm:delete
	vms.DELETE("/:id", handler.DeleteVM, middleware.RequirePermission("vm:delete"))

	// Power and rescue have their own permissions, so a support role can do
	// them without reinstalling or moving anything.
	power := middleware.RequirePermission("vm:power")
	vms.POST("/:id/start", handler.StartVM, power)
	vms.POST("/:id/stop", handler.StopVM, power)
	vms.POST("/:id/force-stop", handler.ForceStopVM, power)
	vms.POST("/:id/restart", handler.RestartVM, power)
	rescue := middleware.RequirePermission("vm:rescue")
	vms.POST("/:id/rescue", handler.RescueVM, rescue)
	vms.POST("/:id/unrescue", handler.UnrescueVM, rescue)

	// The rest of the VM lifecycle - require vm:lifecycle
	lifecycle := vms.Group("/:id")
	lifecycle.Use(middleware.RequirePermission("vm:lifecycle"))
	{
		lifecycle.POST("/rebuild", handler.RebuildVM)
		lifecycle.POST("/suspend", handler.SuspendVM)
		lifecycle.POST("/unsuspend", handler.UnsuspendVM)
		lifecycle.POST("/reset-password", handler.ResetPasswordVM)
		lifecycle.POST("/iso/attach", handler.AttachISOVM)
		lifecycle.POST("/iso/detach", handler.DetachISOVM)
		lifecycle.POST("/clone", handler.CloneVM)
	}

	// Additional data disks - require vm:lifecycle (attach/detach is management)
	disks := vms.Group("/:id/disks")
	disks.Use(middleware.RequirePermission("vm:lifecycle"))
	{
		disks.GET("", handler.ListVMDisks)
		disks.POST("", handler.AttachVMDisk)
		disks.DELETE("/:device", handler.DetachVMDisk)
	}

	// VNC operations - require vm:console
	vnc := vms.Group("/:id/vnc")
	vnc.Use(middleware.RequirePermission("vm:console"))
	{
		vnc.GET("", handler.GetVNCConfig)
		vnc.POST("/refresh", handler.RefreshVNCPassword)
	}

	// VM metrics - require vm:read
	vms.GET("/:id/metrics", handler.GetVMMetrics)
	vms.GET("/:id/operation", handler.GetVMOperation)

	// VM activity log (audit_logs for this VM) - require vm:read
	vms.GET("/:id/activity", handler.GetVMActivity)

	// Console token operations - require vm:console
	consoleToken := vms.Group("/:id/console")
	consoleToken.Use(middleware.RequirePermission("vm:console"))
	{
		consoleToken.POST("/token", handler.GenerateConsoleToken)
		consoleToken.DELETE("/token", handler.RevokeConsoleToken)
		consoleToken.POST("/enable", handler.EnableConsole)
		consoleToken.POST("/disable", handler.DisableConsole)
		consoleToken.POST("/repair", handler.RepairConsole)
	}

	// CPU and disk caps, and an operator's throttle: staff only.
	vms.PUT("/:id/limits", handler.SetVMLimits, middleware.RequirePermission("vm:update"))
	vms.POST("/:id/limits/apply", handler.ApplyVMLimits, middleware.RequirePermission("vm:update"))
	vms.POST("/:id/throttle", handler.ThrottleVM, middleware.RequirePermission("vm:update"))
	vms.DELETE("/:id/throttle", handler.UnthrottleVM, middleware.RequirePermission("vm:update"))
}

// GenerateConsoleToken handles POST /api/v1/vms/:id/console/token.
//
// This is the legacy console-token endpoint. It emitted an absolute WebSocket
// URL built from the internal bind address and used an incompatible VNC token
// claim. It is explicitly contained (disabled) until a later phase unifies the
// proxy path/token contracts with the primary GetVNCConfig endpoint. The route
// shape is preserved, but every request returns a stable 503 without exposing
// any internal endpoint, host, or token detail.
func (h *VMHandler) GenerateConsoleToken(c echo.Context) error {
	return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{
		"error":   "Service Unavailable",
		"code":    "vnc_console_legacy_unavailable",
		"message": "The legacy VNC console endpoint is unavailable; use the primary VNC console endpoint.",
	})
}

func (h *VMHandler) RevokeConsoleToken(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	var req struct {
		JTI string `json:"jti"`
	}
	if err := c.Bind(&req); err != nil || req.JTI == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "Token JTI is required",
		})
	}

	// Authorize the route VM (owner-or-admin). Missing identity → 401; a
	// non-owner or nonexistent VM → 404 (anti-enumeration). This prevents a
	// caller from revoking a token on a VM they do not control.
	if !h.authz.AuthorizeVM(c, id) {
		return nil
	}

	if h.vncService == nil {
		return c.JSON(http.StatusInternalServerError, map[string]interface{}{
			"error":   "Internal Server Error",
			"message": "VNC service not configured",
		})
	}

	// Revoke is scoped to the route VM ID AND JTI, so a token belonging to
	// another tenant's VM cannot be revoked via a caller-supplied JTI. No token
	// details are exposed on success or failure.
	if err := h.vncService.RevokeConsoleTokenForVM(c.Request().Context(), id, req.JTI); err != nil {
		// Both "JTI not found" and "JTI belongs to a different VM" map to 404.
		return c.JSON(http.StatusNotFound, map[string]interface{}{
			"error":   "Not Found",
			"message": "Console token not found",
		})
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message": "Console token revoked",
	})
}

// GetVMMetrics handles GET /api/v1/vms/:id/metrics - Get VM resource metrics
func (h *VMHandler) GetVMMetrics(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error":   "Bad Request",
			"message": "VM ID is required",
		})
	}

	if !h.authorizeVM(c, id) {
		return nil
	}

	// Get VM to find its node
	vm, err := h.service.GetVM(c.Request().Context(), id, false)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrVMNotFound):
			return c.JSON(http.StatusNotFound, map[string]interface{}{
				"error":   "Not Found",
				"message": "VM not found",
			})
		default:
			return c.JSON(http.StatusInternalServerError, map[string]interface{}{
				"error":   "Internal Server Error",
				"message": err.Error(),
			})
		}
	}

	// Try to get live metrics from agent via streaming (1 sample)
	ctx, cancel := context.WithTimeout(c.Request().Context(), 5*time.Second)
	defer cancel()

	metrics, err := h.service.GetVMMetrics(ctx, vm.VM.NodeID, id)
	if err == nil {
		return c.JSON(http.StatusOK, map[string]interface{}{
			"data": map[string]interface{}{
				"cpu_percent":              metrics.CpuPercent,
				"memory_used":              metrics.MemoryUsed,
				"memory_total":             metrics.MemoryTotal,
				"memory_used_percent":      metrics.MemoryUsedPercent,
				"disk_read_bytes_per_sec":  metrics.DiskReadBytesPerSec,
				"disk_write_bytes_per_sec": metrics.DiskWriteBytesPerSec,
				"network_rx_bytes_per_sec": metrics.NetworkRxBytesPerSec,
				"network_tx_bytes_per_sec": metrics.NetworkTxBytesPerSec,
			},
		})
	}

	// Fallback: return allocated resources as static metrics
	ramMB := vm.VM.Resources.RAM
	return c.JSON(http.StatusOK, map[string]interface{}{
		"data": map[string]interface{}{
			"cpu_percent":              float64(0),
			"memory_used":              int64(0),
			"memory_total":             int64(ramMB) * 1024 * 1024,
			"memory_used_percent":      float64(0),
			"disk_read_bytes_per_sec":  int64(0),
			"disk_write_bytes_per_sec": int64(0),
			"network_rx_bytes_per_sec": int64(0),
			"network_tx_bytes_per_sec": int64(0),
		},
	})
}
