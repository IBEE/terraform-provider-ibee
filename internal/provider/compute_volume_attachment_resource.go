package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type vmVolumeAttachmentResource struct {
	client *Client
	vmType string
}

func NewCloudVmVolumeAttachmentResource() resource.Resource {
	return &vmVolumeAttachmentResource{vmType: "cloud"}
}
func NewGpuVmVolumeAttachmentResource() resource.Resource {
	return &vmVolumeAttachmentResource{vmType: "gpu"}
}

func NewVpuVmVolumeAttachmentResource() resource.Resource {
	return &vmVolumeAttachmentResource{vmType: "vpu"}
}

var _ resource.ResourceWithImportState = (*vmVolumeAttachmentResource)(nil)

type vmVolumeAttachmentModel struct {
	ID                    types.String `tfsdk:"id"`
	VmID                  types.String `tfsdk:"vm_id"`
	VolumeID              types.String `tfsdk:"volume_id"`
	Mode                  types.String `tfsdk:"mode"`
	SharedAccessConfirmed types.Bool   `tfsdk:"shared_access_confirmed"`
	ConfirmUnmounted      types.Bool   `tfsdk:"confirm_unmounted"`
	GuestDevice           types.String `tfsdk:"guest_device"`
	MountInstructions     types.String `tfsdk:"mount_instructions"`
	BillingCatalog        types.String `tfsdk:"billing_catalog"`
}

func (r *vmVolumeAttachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_" + r.vmType + "_vm_volume_attachment"
}
func (r *vmVolumeAttachmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{Description: "Attaches an existing block volume to a VM through the VM's attach-volume operation. The attachment is read from the volume (GET /block-storage/volumes/{volume_id}, its attachments entry for vm_id). Destroy calls detach-volume; it does not delete the volume. While the VM runs, the API refuses the detach (409) unless confirm_unmounted is true, so unmount the filesystem in the guest, set confirm_unmounted = true and apply before destroying, or stop the VM first. Import using VM_ID/VOLUME_ID.", Attributes: map[string]schema.Attribute{
		"billing_catalog":         recoveryCatalogAttribute("block_storage (the volume's billing_catalog, ibee_block_volume.<name>.billing_catalog)", true),
		"id":                      schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		"vm_id":                   schema.StringAttribute{Required: true, PlanModifiers: replace},
		"volume_id":               schema.StringAttribute{Required: true, PlanModifiers: replace},
		"mode":                    schema.StringAttribute{Optional: true, Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()}, Description: "single-writer (only this VM writes) or multi-writer (shared raw block access from several VMs, up to 16 on at most two compute hosts, in the same organization, workspace and site; data volumes only, with delete_on_termination off; needs shared_access_confirmed = true). Omit to use the API's default. multi-writer is not a shared file system: ordinary ext4, XFS or NTFS mounted on several VMs at once corrupts data."},
		"shared_access_confirmed": schema.BoolAttribute{Optional: true, Description: "Sent with the attach. The API requires true with mode = multi-writer: it confirms the guests run cluster-aware software with its own locking and fencing. Without it the attach operation fails. Changing it later sends nothing."},
		"confirm_unmounted":       schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), Description: "Set to true only after unmounting the volume's filesystem inside the guest: destroy then sends confirm_unmounted = true with detach-volume, which lets the API detach the volume from a running VM. With false (default) nothing is sent and the API refuses to detach from a running VM (409); stop the VM first. Destroy uses the value saved in state, so apply the change before destroying. Changing it sends nothing to the API."},
		"guest_device":            schema.StringAttribute{Computed: true, Description: "Device name inside the guest, as the API reports it."},
		"mount_instructions":      schema.StringAttribute{Computed: true, Description: "Mount instructions, when the API reports them."},
	}}
}
func (r *vmVolumeAttachmentResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("expected *Client, got %T", req.ProviderData))
		return
	}
	r.client = c
}
func (r *vmVolumeAttachmentResource) route(vmID string) string {
	return "/compute/" + r.vmType + "-vms/" + url.PathEscape(vmID)
}

// refresh finds the attachment in the volume's attachments (the VM read has
// no data_volumes). The billing_catalog is the volume's, the one the attach sends.
func (r *vmVolumeAttachmentResource) refresh(ctx context.Context, m *vmVolumeAttachmentModel) (bool, error) {
	var v blockVolumeAPI
	if err := r.client.do(ctx, http.MethodGet, blockVolumePath(m.VolumeID.ValueString()), nil, &v); err != nil {
		return false, err
	}
	if v.Attachments == nil {
		return false, fmt.Errorf("the volume read has no attachments list, so the attachment cannot be read")
	}
	for _, a := range *v.Attachments {
		if a.VmID == nil || *a.VmID != m.VmID.ValueString() {
			continue
		}
		if err := hydrateRecoveryCatalog(&m.BillingCatalog, v.Metadata.BillingCatalog); err != nil {
			return false, err
		}
		m.ID = types.StringValue(m.VmID.ValueString() + "/" + m.VolumeID.ValueString())
		if a.Mode != "" {
			m.Mode = types.StringValue(a.Mode)
		} else if m.Mode.IsUnknown() {
			m.Mode = types.StringNull()
		}
		m.GuestDevice = types.StringPointerValue(a.GuestDevice)
		m.MountInstructions = types.StringPointerValue(a.MountInstructions)
		return true, nil
	}
	return false, nil
}
func (r *vmVolumeAttachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m vmVolumeAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	catalog, err := recoveryCatalogBody(m.BillingCatalog)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("billing_catalog"), "Invalid attachment billing catalog", err.Error())
		return
	}
	body := map[string]any{"volume_id": m.VolumeID.ValueString()}
	if !m.Mode.IsNull() && !m.Mode.IsUnknown() {
		body["mode"] = m.Mode.ValueString()
	}
	if !m.SharedAccessConfirmed.IsNull() && !m.SharedAccessConfirmed.IsUnknown() {
		body["shared_access_confirmed"] = m.SharedAccessConfirmed.ValueBool()
	}
	if catalog != nil {
		body["billing_catalog"] = catalog
	}
	var accepted operationAccepted
	if err := r.client.doH(ctx, http.MethodPost, r.route(m.VmID.ValueString())+"/actions/attach-volume", map[string]string{"X-Idempotency-Key": idempotencyKey()}, body, &accepted); err != nil {
		resp.Diagnostics.AddError("Failed to attach volume", err.Error())
		return
	}
	m.ID = types.StringValue(m.VmID.ValueString() + "/" + m.VolumeID.ValueString())
	m.GuestDevice = types.StringNull()
	m.MountInstructions = types.StringNull()
	if m.Mode.IsUnknown() {
		m.Mode = types.StringNull()
	}
	if m.BillingCatalog.IsUnknown() {
		m.BillingCatalog = types.StringNull()
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if accepted.OperationID == "" {
		resp.Diagnostics.AddError("Invalid attach response", "API returned no operation_id; attachment identity is retained for recovery.")
		return
	}
	if err := r.client.waitOperation(ctx, accepted.OperationID, 0); err != nil {
		resp.Diagnostics.AddError("Volume attach did not complete", err.Error())
		return
	}
	found, err := r.refresh(ctx, &m)
	if err != nil {
		resp.Diagnostics.AddError("Failed to refresh attachment", err.Error())
		return
	}
	if !found {
		resp.Diagnostics.AddError("Volume attach unconfirmed", "Operation succeeded but the volume does not list an attachment to this VM.")
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
func (r *vmVolumeAttachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m vmVolumeAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := r.refresh(ctx, &m)
	if IsNotFound(err) || (err == nil && !found) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to read volume attachment", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
func (r *vmVolumeAttachmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m vmVolumeAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := r.refresh(ctx, &m)
	if err != nil {
		resp.Diagnostics.AddError("Failed to refresh volume attachment", err.Error())
		return
	}
	if !found {
		resp.Diagnostics.AddError("Volume attachment disappeared", "Refresh and apply to restore the attachment.")
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
func (r *vmVolumeAttachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m vmVolumeAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// confirm_unmounted is sent only when the customer set it to true.
	body := map[string]any{"volume_id": m.VolumeID.ValueString()}
	if known(m.ConfirmUnmounted) && m.ConfirmUnmounted.ValueBool() {
		body["confirm_unmounted"] = true
	}
	var accepted operationAccepted
	err := r.client.doH(ctx, http.MethodPost, r.route(m.VmID.ValueString())+"/actions/detach-volume", map[string]string{"X-Idempotency-Key": idempotencyKey()}, body, &accepted)
	if IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Failed to detach volume", err.Error())
		return
	}
	if accepted.OperationID == "" {
		resp.Diagnostics.AddError("Invalid detach response", "API returned no operation_id; attachment remains tracked.")
		return
	}
	if err := r.client.waitOperation(ctx, accepted.OperationID, 0); err != nil {
		resp.Diagnostics.AddError("Volume detach did not complete", err.Error())
	}
}
func (r *vmVolumeAttachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		resp.Diagnostics.AddError("Invalid import ID", "Expected VM_ID/VOLUME_ID.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("vm_id"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("volume_id"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("confirm_unmounted"), false)...)
}
