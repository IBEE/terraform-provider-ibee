package provider

// Managed Kubernetes data sources (contract 0.16.0): the plans the API sells, one
// cluster as the API answers it, and a cluster's kubeconfig. They relay the API's
// answers; the kubeconfig is the only place the provider handles a cluster
// credential, and only when a configuration declares it.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------- ibee_kubernetes_plans

var _ datasource.DataSourceWithConfigure = (*kubernetesPlansDataSource)(nil)

type kubernetesPlansDataSource struct{ client *Client }

func NewKubernetesPlansDataSource() datasource.DataSource { return &kubernetesPlansDataSource{} }

var kubernetesTierPriceType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"sku_code":           types.StringType,
	"hourly_price_minor": types.Int64Type,
	"currency":           types.StringType,
}}

var kubernetesTiersType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"standard": kubernetesTierPriceType,
	"ha":       kubernetesTierPriceType,
}}

func (d *kubernetesPlansDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_plans"
}

func (d *kubernetesPlansDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	tier := func(description string) schema.SingleNestedAttribute {
		return schema.SingleNestedAttribute{Computed: true, Description: description + " Null when Billing has no hourly price for it in this currency.", Attributes: map[string]schema.Attribute{
			"sku_code":           schema.StringAttribute{Computed: true, Description: "The tier's cluster SKU, such as MK8S-CLUSTER-STANDARD."},
			"hourly_price_minor": schema.Int64Attribute{Computed: true, Description: "Price per cluster-hour in the currency's minor unit (paise for INR)."},
			"currency":           schema.StringAttribute{Computed: true, Description: "Currency of the price."},
		}}
	}
	resp.Schema = schema.Schema{
		Description: "Where Managed Kubernetes is sold and each availability tier's price per cluster-hour, from the billing catalog, as the API lists them. Workers are billed separately as cloud VMs at their plan's price (ibee_compute_plans). Requires kubernetes.read.",
		Attributes: map[string]schema.Attribute{
			"currency":   schema.StringAttribute{Optional: true, Description: "ISO 4217 code of the currency to quote prices in. Omit to use the API's default (INR)."},
			"site_codes": schema.ListAttribute{Computed: true, ElementType: types.StringType, Description: "Site codes where clusters can be created (site_code of ibee_sites). Empty when Kubernetes is not sold anywhere yet."},
			"tiers": schema.SingleNestedAttribute{Computed: true, Description: "Each tier's cluster charge, on top of its workers' VM prices.", Attributes: map[string]schema.Attribute{
				"standard": tier("One control-plane replica."),
				"ha":       tier("Three control-plane replicas, with every pool's workers spread across hosts."),
			}},
		},
	}
}

func (d *kubernetesPlansDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureDataSource(req, resp)
}

type kubernetesTierPriceAPI struct {
	SKUCode          string `json:"skuCode"`
	HourlyPriceMinor *int64 `json:"hourlyPriceMinor"`
	Currency         string `json:"currency"`
}

func kubernetesTierPriceValue(price *kubernetesTierPriceAPI) types.Object {
	if price == nil {
		return types.ObjectNull(kubernetesTierPriceType.AttrTypes)
	}
	return types.ObjectValueMust(kubernetesTierPriceType.AttrTypes, map[string]attr.Value{
		"sku_code":           kubernetesString(price.SKUCode),
		"hourly_price_minor": types.Int64PointerValue(price.HourlyPriceMinor),
		"currency":           kubernetesString(price.Currency),
	})
}

func (d *kubernetesPlansDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var currency types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("currency"), &currency)...)
	if resp.Diagnostics.HasError() {
		return
	}
	requestPath := "/kubernetes/plans"
	if knownString(currency) && currency.ValueString() != "" {
		requestPath += "?currency=" + url.QueryEscape(currency.ValueString())
	}
	var out struct {
		SiteCodes *[]string `json:"siteCodes"`
		Tiers     struct {
			Standard *kubernetesTierPriceAPI `json:"standard"`
			HA       *kubernetesTierPriceAPI `json:"ha"`
		} `json:"tiers"`
	}
	if err := d.client.do(ctx, http.MethodGet, requestPath, nil, &out); err != nil {
		resp.Diagnostics.AddError("Failed to list Kubernetes plans", err.Error())
		return
	}
	if out.SiteCodes == nil {
		resp.Diagnostics.AddError("Invalid Kubernetes plans response", "The response omitted the siteCodes array.")
		return
	}
	siteCodes, diags := types.ListValueFrom(ctx, types.StringType, *out.SiteCodes)
	resp.Diagnostics.Append(diags...)
	tiers := types.ObjectValueMust(kubernetesTiersType.AttrTypes, map[string]attr.Value{
		"standard": kubernetesTierPriceValue(out.Tiers.Standard),
		"ha":       kubernetesTierPriceValue(out.Tiers.HA),
	})
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("currency"), currency)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("site_codes"), siteCodes)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("tiers"), tiers)...)
}

// ---------------------------------------------------------------- ibee_kubernetes_cluster

var _ datasource.DataSourceWithConfigure = (*kubernetesClusterDataSource)(nil)

type kubernetesClusterDataSource struct{ client *Client }

func NewKubernetesClusterDataSource() datasource.DataSource { return &kubernetesClusterDataSource{} }

func (d *kubernetesClusterDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_cluster"
}

// kubernetesClusterDataAttributes are the KubernetesCluster fields, by their API names.
func kubernetesClusterDataAttributes() map[string]schema.Attribute {
	text := func(description string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, Description: description}
	}
	number := func(description string) schema.Int64Attribute {
		return schema.Int64Attribute{Computed: true, Description: description}
	}
	return map[string]schema.Attribute{
		"id":                    schema.StringAttribute{Required: true, Description: "Cluster ID."},
		"name":                  text("Cluster name."),
		"state":                 text("provisioning, running, failed, deleting or deleted."),
		"site_id":               text("The cluster's site."),
		"kubernetes_version":    text("Kubernetes release, such as v1.37.1."),
		"tier":                  text("standard or ha."),
		"tier_sku_code":         text("The tier's cluster SKU."),
		"network_mode":          text("create when the cluster made its VPC, existing when it uses one from the workspace."),
		"connectivity":          text("public_ip, nat or private."),
		"vpc_id":                text("The cluster's VPC."),
		"subnet_id":             text("The cluster's subnet."),
		"nat_gateway_id":        text("The NAT gateway the workers use."),
		"firewall_group_id":     text("The cluster's firewall group."),
		"customer_api_endpoint": text("The Kubernetes API URL the kubeconfig points at. Null until the cluster is running and its kubeconfig is ready."),
		"created_at":            text("When the cluster was created."),
		"updated_at":            text("When the cluster last changed."),
		"endpoint": schema.SingleNestedAttribute{Computed: true, Description: "The control plane's address inside IBEE.", Attributes: map[string]schema.Attribute{
			"address":  text("Control-plane address."),
			"api_port": number("Kubernetes API port."),
		}},
		"node_pools": schema.ListNestedAttribute{Computed: true, Description: "Every node pool of the cluster.", NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"id":         text("Node pool ID."),
			"name":       text("Node pool name."),
			"state":      text("provisioning, ready, failed, deleting or deleted."),
			"sku_code":   text("The workers' cloud VM plan SKU."),
			"cpu":        number("vCPUs of each worker."),
			"memory_mib": number("Memory of each worker in MiB."),
			"disk_gib":   number("Disk of each worker in GiB."),
			"replicas":   number("The fixed worker count; null while the pool autoscales."),
			"autoscaling": schema.SingleNestedAttribute{Computed: true, Description: "Autoscaling bounds; null for a fixed pool.", Attributes: map[string]schema.Attribute{
				"min_replicas": number("Fewest workers."),
				"max_replicas": number("Most workers."),
			}},
			"spread_across_hosts": schema.BoolAttribute{Computed: true, Description: "Whether the pool's workers are spread across hosts (ha tier)."},
			"created_at":          text("When the pool was created."),
			"updated_at":          text("When the pool last changed."),
		}}},
		"last_operation": schema.SingleNestedAttribute{Computed: true, Description: "The most recent operation: what the cluster is doing now, or why it last failed.", Attributes: map[string]schema.Attribute{
			"id":               text("Operation ID."),
			"kind":             text("What the operation does, for example create_cluster or scale_node_pool."),
			"state":            text("pending, running, succeeded, failed or cancelled."),
			"node_pool_id":     text("The node pool it changes, if any."),
			"phase":            text("The step it is on (or failed in): network, firewall, control_plane, workers or cluster."),
			"progress_message": text("Progress, in words."),
			"waiting_reason":   text("worker_capacity while the site has no room for the workers; null otherwise."),
			"waiting_since":    text("Since when it waits."),
			"retrying_since":   text("Since when it has been waiting on one of IBEE's own services."),
			"error_code":       text("Why it failed."),
			"error_message":    text("Why it failed, in words."),
			"created_at":       text("When it started."),
			"completed_at":     text("When it ended."),
		}},
	}
}

func (d *kubernetesClusterDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "One Managed Kubernetes cluster, by ID, as the API answers it: its state, network, every node pool and its latest operation. It never carries the kubeconfig (see ibee_kubernetes_kubeconfig). Requires kubernetes.read.",
		Attributes:  kubernetesClusterDataAttributes(),
	}
}

func (d *kubernetesClusterDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureDataSource(req, resp)
}

func (d *kubernetesClusterDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var id types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("id"), &id)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var out map[string]any
	if err := d.client.do(ctx, http.MethodGet, kubernetesClusterPath(id.ValueString()), nil, &out); err != nil {
		resp.Diagnostics.AddError("Failed to read Kubernetes cluster", err.Error())
		return
	}
	for name, attribute := range kubernetesClusterDataAttributes() {
		if name == "id" {
			continue
		}
		value, err := networkValue(attribute.GetType(), out[name])
		if err != nil {
			resp.Diagnostics.AddError("Invalid Kubernetes cluster response", fmt.Sprintf("%s: %v", name, err))
			return
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(name), value)...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

// ---------------------------------------------------------------- ibee_kubernetes_kubeconfig

var _ datasource.DataSourceWithConfigure = (*kubernetesKubeconfigDataSource)(nil)

type kubernetesKubeconfigDataSource struct{ client *Client }

func NewKubernetesKubeconfigDataSource() datasource.DataSource {
	return &kubernetesKubeconfigDataSource{}
}

type kubernetesKubeconfigModel struct {
	ClusterID            types.String `tfsdk:"cluster_id"`
	Filename             types.String `tfsdk:"filename"`
	RawConfig            types.String `tfsdk:"raw_config"`
	Host                 types.String `tfsdk:"host"`
	ClusterCACertificate types.String `tfsdk:"cluster_ca_certificate"`
	ClientCertificate    types.String `tfsdk:"client_certificate"`
	ClientKey            types.String `tfsdk:"client_key"`
}

func (d *kubernetesKubeconfigDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_kubeconfig"
}

func (d *kubernetesKubeconfigDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A Managed Kubernetes cluster's kubeconfig (POST /kubernetes/clusters/{cluster_id}/kubeconfig), with the values the kubernetes and helm providers take (host, cluster_ca_certificate, client_certificate, client_key) read from its current context. " +
			"Warning: every read (each plan and apply) generates a new kubeconfig for the token's owner, with its own client certificate bound to cluster-admin, named kubeconfig and expiring after 30 days, as the API's defaults give it. Each one stays valid until it expires or is revoked, and is listed in ibee_kubernetes_kubeconfigs; revoke the ones you no longer need in the portal's Access tab or with the API (revokeKubernetesKubeconfig). An API before contract 0.18.1 instead returns the same permanent credential on every read. " +
			"Declaring this data source writes the credential to Terraform state, and to saved plan files, in plain text. Sensitive only hides raw_config, client_certificate and client_key from plan and apply output. Use it only with a state backend that encrypts state and limits who can read it, keep state and plan files out of source control, and revoke a kubeconfig that leaks. " +
			"The ibee_kubernetes_cluster resource never stores the kubeconfig: declaring this data source is the opt-in. Every read needs a token with kubernetes.write, and the cluster's access setting (ibee_kubernetes_cluster_access) must let the token's owner generate admin kubeconfigs (otherwise 403 kubeconfig_forbidden or kubeconfig_role_forbidden). While the credential is still being prepared the API answers 409 kubeconfig_pending and the provider asks again until the provider's operation_timeout (20m by default) ends; a cluster that is not running answers 409 cluster_not_running.",
		Attributes: map[string]schema.Attribute{
			"cluster_id":             schema.StringAttribute{Required: true, Description: "The cluster's ID (ibee_kubernetes_cluster.id)."},
			"filename":               schema.StringAttribute{Computed: true, Description: "The file name the API suggests, such as web.kubeconfig."},
			"raw_config":             schema.StringAttribute{Computed: true, Sensitive: true, Description: "The kubeconfig YAML, as the API returns it: an administrator credential, new on every read."},
			"host":                   schema.StringAttribute{Computed: true, Description: "The Kubernetes API URL (the current context's cluster server). Null when the kubeconfig cannot be read."},
			"cluster_ca_certificate": schema.StringAttribute{Computed: true, Description: "The cluster's CA certificate, PEM (decoded from certificate-authority-data). Null when the kubeconfig cannot be read."},
			"client_certificate":     schema.StringAttribute{Computed: true, Sensitive: true, Description: "The administrator client certificate, PEM (decoded from client-certificate-data). Null when the kubeconfig cannot be read."},
			"client_key":             schema.StringAttribute{Computed: true, Sensitive: true, Description: "The administrator client key, PEM (decoded from client-key-data). Null when the kubeconfig cannot be read."},
		},
	}
}

func (d *kubernetesKubeconfigDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configureDataSource(req, resp)
}

type kubernetesKubeconfigAPI struct {
	Filename   string `json:"filename"`
	Kubeconfig string `json:"kubeconfig"`
}

// kubernetesKubeconfig asks for a cluster's kubeconfig. While the credential is
// being prepared the API answers 409 kubeconfig_pending; it is asked again until
// the provider's operation_timeout ends.
func (c *Client) kubernetesKubeconfig(ctx context.Context, clusterID string) (kubernetesKubeconfigAPI, error) {
	ctx, cancel := context.WithTimeout(ctx, c.computeTimeout())
	defer cancel()
	for {
		var out kubernetesKubeconfigAPI
		err := c.do(ctx, http.MethodPost, kubernetesClusterPath(clusterID)+"/kubeconfig", nil, &out)
		if !kubernetesRefusal(err, "kubeconfig_pending") {
			return out, err
		}
		if waitErr := waitContext(ctx, c.pollDelay()); waitErr != nil {
			return out, fmt.Errorf("%w (still pending when operation_timeout ended: %v)", err, waitErr)
		}
	}
}

func (d *kubernetesKubeconfigDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m kubernetesKubeconfigModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	out, err := d.client.kubernetesKubeconfig(ctx, m.ClusterID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to get Kubernetes kubeconfig", err.Error())
		return
	}
	if strings.TrimSpace(out.Kubeconfig) == "" {
		resp.Diagnostics.AddError("Invalid Kubernetes kubeconfig response", "The answer carried no kubeconfig.")
		return
	}
	m.Filename = kubernetesString(out.Filename)
	m.RawConfig = types.StringValue(out.Kubeconfig)
	m.Host, m.ClusterCACertificate, m.ClientCertificate, m.ClientKey = types.StringNull(), types.StringNull(), types.StringNull(), types.StringNull()
	if credentials, err := parseKubeconfig(out.Kubeconfig); err != nil {
		resp.Diagnostics.AddWarning("Kubeconfig not read", "raw_config is set, but host and the certificates are null: "+err.Error())
	} else {
		m.Host = kubernetesString(credentials.host)
		m.ClusterCACertificate = kubernetesString(credentials.clusterCA)
		m.ClientCertificate = kubernetesString(credentials.clientCertificate)
		m.ClientKey = kubernetesString(credentials.clientKey)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

type kubeconfigCredentials struct {
	host, clusterCA, clientCertificate, clientKey string
}

// parseKubeconfig reads the current context's server, CA and client credential.
// Without a current context, a kubeconfig with one cluster and one user is read.
// Errors never quote the kubeconfig.
func parseKubeconfig(raw string) (kubeconfigCredentials, error) {
	var file struct {
		CurrentContext string `yaml:"current-context"`
		Clusters       []struct {
			Name    string `yaml:"name"`
			Cluster struct {
				Server                   string `yaml:"server"`
				CertificateAuthorityData string `yaml:"certificate-authority-data"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
		Contexts []struct {
			Name    string `yaml:"name"`
			Context struct {
				Cluster string `yaml:"cluster"`
				User    string `yaml:"user"`
			} `yaml:"context"`
		} `yaml:"contexts"`
		Users []struct {
			Name string `yaml:"name"`
			User struct {
				ClientCertificateData string `yaml:"client-certificate-data"`
				ClientKeyData         string `yaml:"client-key-data"`
			} `yaml:"user"`
		} `yaml:"users"`
	}
	var credentials kubeconfigCredentials
	if err := yaml.Unmarshal([]byte(raw), &file); err != nil {
		return credentials, fmt.Errorf("the kubeconfig is not valid YAML")
	}
	clusterName, userName := "", ""
	for _, c := range file.Contexts {
		if c.Name == file.CurrentContext || (file.CurrentContext == "" && len(file.Contexts) == 1) {
			clusterName, userName = c.Context.Cluster, c.Context.User
		}
	}
	if clusterName == "" && len(file.Clusters) == 1 {
		clusterName = file.Clusters[0].Name
	}
	if userName == "" && len(file.Users) == 1 {
		userName = file.Users[0].Name
	}
	found := false
	for _, c := range file.Clusters {
		if c.Name == clusterName {
			found = true
			credentials.host = c.Cluster.Server
			ca, err := decodeKubeconfigData(c.Cluster.CertificateAuthorityData)
			if err != nil {
				return kubeconfigCredentials{}, fmt.Errorf("certificate-authority-data of cluster %q is not base64", clusterName)
			}
			credentials.clusterCA = ca
		}
	}
	if !found {
		return kubeconfigCredentials{}, fmt.Errorf("the kubeconfig names no cluster for its current context")
	}
	found = false
	for _, u := range file.Users {
		if u.Name == userName {
			found = true
			certificate, err := decodeKubeconfigData(u.User.ClientCertificateData)
			if err != nil {
				return kubeconfigCredentials{}, fmt.Errorf("client-certificate-data of user %q is not base64", userName)
			}
			key, err := decodeKubeconfigData(u.User.ClientKeyData)
			if err != nil {
				return kubeconfigCredentials{}, fmt.Errorf("client-key-data of user %q is not base64", userName)
			}
			credentials.clientCertificate, credentials.clientKey = certificate, key
		}
	}
	if !found {
		return kubeconfigCredentials{}, fmt.Errorf("the kubeconfig names no user for its current context")
	}
	return credentials, nil
}

func decodeKubeconfigData(value string) (string, error) {
	value = strings.Join(strings.Fields(value), "")
	if value == "" {
		return "", nil
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}
