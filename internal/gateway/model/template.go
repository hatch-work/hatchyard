package model

// TemplateWork is the cluster part of a template install's plan, the one
// queue request the agent runs with the engine (Ruling T6 of the templates
// spec): the hardened namespace and its quota, the install's ArgoCD
// AppProject, the recipe components, each built component's Secret
// <component>-env, and the public hosts. It holds no secret: env values
// keep their ${dep...} and ${input...} references and credentials are
// named "<type>.<field>"; both are resolved on the box. The agent builds
// every object itself, from the template built into its own binary, and
// refuses work that is not what that template makes for these names.
type TemplateWork struct {
	Template  string `json:"template"`
	Install   string `json:"install"`
	Namespace string `json:"namespace"`
	// RepoURL is the install's repository, the AppProject's only source.
	RepoURL string `json:"repo_url"`
	// Quota is what the built components may use at most, blue/green
	// copies included; the recipe components' share is added on the box.
	Quota TemplateQuota `json:"quota"`
	// IngressPorts are the container ports Traefik may reach.
	IngressPorts []int           `json:"ingress_ports"`
	Apps         []TemplateApp   `json:"apps"`
	Env          []TemplateEnv   `json:"env"`
	Hosts        []TemplateHosts `json:"hosts"`
}

// TemplateQuota is a template namespace's quota for its built components.
type TemplateQuota struct {
	CPU       string `json:"cpu"`
	Memory    string `json:"memory"`
	Ephemeral string `json:"ephemeral"`
	Pods      int    `json:"pods"`
}

// TemplateApp is a recipe component, installed into the install's
// namespace the way requires are: App is <install>-d-<component>.
type TemplateApp struct {
	Component string            `json:"component"`
	App       string            `json:"app"`
	Recipe    string            `json:"recipe"`
	Version   string            `json:"version,omitempty"`
	Size      string            `json:"size"`
	Config    map[string]string `json:"config"`
	Setup     string            `json:"setup"`
}

// TemplateEnv is the Secret a built component reads with envFrom.
type TemplateEnv struct {
	Component string            `json:"component"`
	Secret    string            `json:"secret"`
	Env       map[string]string `json:"env"`
	// Creds maps variables to "<type>.<field>" of the bound credentials.
	Creds map[string]string `json:"creds"`
}

// TemplateHosts is the public hosts of one built component: the stack's
// host first, then the team's own domains. The agent checks them against
// every Ingress on the stack and makes the Ingresses itself.
type TemplateHosts struct {
	Component string   `json:"component"`
	Service   string   `json:"service"`
	Hosts     []string `json:"hosts"`
}
