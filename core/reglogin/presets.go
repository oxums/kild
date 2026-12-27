package reglogin

// What each registry needs, in one line, and the page that makes it. The
// dashboard, the CLI and the assistant all read it from here.

import "strings"

// Preset is one registry people use.
type Preset struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Host       string `json:"host,omitempty" doc:"Its host; empty when everybody has their own (HostHint shows how it looks)."`
	HostHint   string `json:"hostHint,omitempty"`
	UserLabel  string `json:"userLabel"`
	User       string `json:"user,omitempty" doc:"The user name when it is always the same."`
	UserHint   string `json:"userHint,omitempty"`
	TokenLabel string `json:"tokenLabel"`
	Need       string `json:"need" doc:"What is needed, in one line."`
	TokenURL   string `json:"tokenUrl,omitempty" doc:"The page that makes the token, with the right boxes ticked where the registry allows that."`
	suffix     string // hosts of this registry
}

// Presets are the registries Kild knows by name; the last one is any other.
func Presets() []Preset { return presets }

var presets = []Preset{
	{ID: "github", Title: "GitHub", Host: "ghcr.io", UserLabel: "GitHub user name", UserHint: "The name of the account that made the token.", TokenLabel: "Classic token",
		Need:     "A classic token with read:packages. GitHub's registry does not take fine-grained tokens.",
		TokenURL: "https://github.com/settings/tokens/new?description=Kild%20registry&scopes=read:packages"},
	{ID: "dockerhub", Title: "Docker Hub", Host: "docker.io", UserLabel: "Docker ID", UserHint: "Your Docker ID, not your email address. For an organization's token: the organization's name.", TokenLabel: "Personal access token",
		Need:     "A personal access token with the permission Repo Read-only. Any free account also raises the pull limit.",
		TokenURL: "https://app.docker.com/settings/personal-access-tokens"},
	{ID: "gitlab", Title: "GitLab", Host: "registry.gitlab.com", UserLabel: "GitLab user name", UserHint: "Your user name, or the name of the deploy token.", TokenLabel: "Token",
		Need:     "A personal, project or deploy token with read_registry.",
		TokenURL: "https://gitlab.com/-/user_settings/personal_access_tokens?name=Kild+registry&scopes=read_registry"},
	{ID: "huggingface", Title: "Hugging Face", Host: "cr.hf.co", UserLabel: "Hugging Face user name", UserHint: "Your user name on huggingface.co.", TokenLabel: "Access token",
		Need:     "An access token of the type Read.",
		TokenURL: "https://huggingface.co/settings/tokens/new?tokenType=read&displayName=kild-registry"},
	{ID: "quay", Title: "Quay", Host: "quay.io", UserLabel: "Robot account", UserHint: "Like acme+kild.", TokenLabel: "Robot token",
		Need:     "A robot account that may read the repository.",
		TokenURL: "https://docs.quay.io/glossary/robot-accounts.html"},
	{ID: "google", Title: "Google Cloud", HostHint: "europe-west1-docker.pkg.dev", UserLabel: "User name", User: "_json_key", UserHint: "_json_key for a key file.", TokenLabel: "Key file (JSON)", suffix: ".pkg.dev",
		Need:     "The JSON key of a service account with the role Artifact Registry Reader. Paste the whole file.",
		TokenURL: "https://console.cloud.google.com/iam-admin/serviceaccounts"},
	{ID: "aws", Title: "AWS ECR", HostHint: "123456789012.dkr.ecr.eu-central-1.amazonaws.com", UserLabel: "Access key ID", UserHint: "Starts with AKIA.", TokenLabel: "Secret access key", suffix: ".amazonaws.com",
		Need:     "An access key of a user with the policy AmazonEC2ContainerRegistryPullOnly. ECR's own logins end after 12 hours; Kild makes a new one from the key when it needs it.",
		TokenURL: "https://console.aws.amazon.com/iam/home#/users"},
	{ID: "azure", Title: "Azure", HostHint: "example.azurecr.io", UserLabel: "Token name or application ID", UserHint: "The name of the token, or the application ID of a service principal.", TokenLabel: "Password", suffix: ".azurecr.io",
		Need:     "A token of the registry with the scope map _repositories_pull, or a service principal with the role AcrPull.",
		TokenURL: "https://portal.azure.com/#browse/Microsoft.ContainerRegistry%2Fregistries"},
	{ID: "other", Title: "Another registry", HostHint: "registry.example.com:5000", UserLabel: "User name", UserHint: "As for docker login.", TokenLabel: "Password or token",
		Need: "What docker login takes for this registry. A token that may only read is enough."},
}

func presetOf(host string) Preset {
	for _, p := range presets {
		if p.Host == host || p.suffix != "" && strings.HasSuffix(host, p.suffix) || p.ID == "aws" && strings.HasSuffix(host, ".amazonaws.com.cn") {
			return p
		}
	}
	return presets[len(presets)-1]
}
