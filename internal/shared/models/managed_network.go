package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ManagedNetwork is an administrator-defined virtual network (bridge/NAT/isolated)
// on a node — the "Network" concept (distinct from per-VM IP records
// and from IP pools).
type ManagedNetwork struct {
	ID        string  `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
	Name      string  `json:"name" gorm:"type:varchar(100);not null" validate:"required,max=100"`
	Type      string  `json:"type" gorm:"type:varchar(20);not null;default:'bridge'"` // bridge, nat, isolated
	Bridge    string  `json:"bridge" gorm:"type:varchar(50)"`
	Subnet    string  `json:"subnet" gorm:"type:varchar(64)"`
	Gateway   string  `json:"gateway" gorm:"type:varchar(64)"`
	DHCPStart string  `json:"dhcp_start" gorm:"column:dhcp_start;type:varchar(64)"`
	DHCPEnd   string  `json:"dhcp_end" gorm:"column:dhcp_end;type:varchar(64)"`
	VLANID    int     `json:"vlan_id" gorm:"column:vlan_id;not null;default:0"`
	NodeID    *string `json:"node_id,omitempty" gorm:"type:uuid;index"`
	// UserID is the tenant that owns a VPC. NULL means administrator-owned.
	// Two tenants may hold the SAME subnet — isolation comes from a router
	// namespace per VPC on the node, not from unique addressing — so ownership
	// is what scopes visibility and the overlap check.
	UserID    *string        `json:"user_id,omitempty" gorm:"type:uuid;index"`
	CreatedAt time.Time      `json:"created_at" gorm:"not null;default:NOW()"`
	UpdatedAt time.Time      `json:"updated_at" gorm:"not null;default:NOW()"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`

	// Region is filled for listings from the node this network was created
	// on. A VPC reaches other regions only through the private network
	// overlay (PlaceableRegions). Surfacing it stops a customer picking a
	// network in the wrong location.
	RegionID      string `json:"region_id,omitempty" gorm:"-"`
	RegionName    string `json:"region_name,omitempty" gorm:"-"`
	RegionCountry string `json:"region_country,omitempty" gorm:"-"`
	// Nameservers are a VPC's resolvers for its VMs, filled from its address
	// pool for listings; empty is the built-in ones.
	Nameservers string `json:"nameservers" gorm:"-"`

	// VNI is the VPC's VXLAN network id, given the first time it has VMs on
	// more than one node; 0 until then. Read-only here: it is written by
	// column name when it is allocated.
	VNI int `json:"vni,omitempty" gorm:"column:vni;->"`
	// Nodes are the nodes a VPC is on and MTU what its guests are told to
	// use (0: the usual 1500); both filled for listings.
	Nodes []VPCNodeView `json:"nodes,omitempty" gorm:"-"`
	MTU   int           `json:"mtu,omitempty" gorm:"-"`
	// PlaceableNodes are the nodes a new VM of the VPC may be put on,
	// PlaceableRegions the ids of the regions those nodes are in.
	PlaceableNodes   []VPCNodeView `json:"placeable_nodes,omitempty" gorm:"-"`
	PlaceableRegions []string      `json:"placeable_region_ids,omitempty" gorm:"-"`
}

// TableName specifies the table name for ManagedNetwork.
func (ManagedNetwork) TableName() string { return "managed_networks" }

// BeforeCreate hook for ManagedNetwork.
func (n *ManagedNetwork) BeforeCreate(tx *gorm.DB) error {
	if n.ID == "" {
		n.ID = uuid.New().String()
	}
	return nil
}
