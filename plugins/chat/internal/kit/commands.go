package kit

import (
	"slices"
	"strings"
)

// Command is one chat command as platforms register it (D398). core/chatops
// runs them; its text parser and field names must match this table.
type Command struct {
	Name, Description string // Discord: at most 100 characters each description
	Fields            []Field
}

// Field is one argument of a command. Required ones come first.
type Field struct {
	Name, Description string
	Required          bool
	Number            bool // a whole number from 1
	Suggest           bool // values are offered while typing, where the platform can
}

func service(required bool, what string) Field {
	return Field{Name: "service", Description: what, Required: required, Suggest: true}
}

func environment(required bool, what string) Field {
	return Field{Name: "environment", Description: what, Required: required, Suggest: true}
}

const whichEnvironment = "The environment it is in, when the name is in several. Pick one or type its name"

// Commands are Kild's chat commands, in the order help shows them.
var Commands = []Command{
	{"help", "List Kild's commands and how to name things", nil},
	{"status", "See what runs and how it is", []Field{
		service(false, "Only this service. Pick one or type its name"),
		environment(false, "Everything in this environment. Pick one or type its name")}},
	{"deploy", "Deploy a service's current revision again", []Field{
		service(true, "The service to deploy. Pick one or type its name"), environment(false, whichEnvironment)}},
	{"rollback", "Put a service back to its previous deployment", []Field{
		service(true, "The service to roll back. Pick one or type its name"), environment(false, whichEnvironment)}},
	{"logs", "Show a service's newest log lines, secrets masked", []Field{
		service(true, "The service whose logs to show. Pick one or type its name"), environment(false, whichEnvironment),
		{Name: "lines", Description: "How many of the newest lines to show, up to the limit set in Kild", Number: true}}},
	{"sleep", "Put an environment to sleep until it is needed", []Field{
		environment(true, "The environment to put to sleep. Pick one or type its name")}},
	{"wake", "Wake a sleeping environment", []Field{
		environment(true, "The environment to wake. Pick one or type its name")}},
	{"approve", "Approve a change or deployment that waits for approval", []Field{
		{Name: "request", Description: "The waiting request. Pick one or paste its id (crq_…)", Required: true, Suggest: true}}},
	{"reject", "Reject a change or deployment that waits for approval", []Field{
		{Name: "request", Description: "The waiting request. Pick one or paste its id (crq_…)", Required: true, Suggest: true},
		{Name: "reason", Description: "Why, for the person who asked"}}},
	{"ask", "Ask the Kild assistant about your projects", []Field{
		{Name: "question", Description: "Your question, such as: why did the last deploy of api fail?", Required: true}}},
	{"link", "Link this chat account to your Kild account, so commands run as you", nil},
	{"unlink", "Unlink this chat account from your Kild account", nil},
	{"whoami", "See which Kild account your commands run as", nil},
}

// IsCommand reports whether Kild has a command of this name.
func IsCommand(name string) bool {
	return slices.ContainsFunc(Commands, func(c Command) bool { return c.Name == name })
}

// Usage is a command's fields for platforms that take one text: "<service> [environment]".
func (c Command) Usage() string {
	var out []string
	for _, f := range c.Fields {
		if f.Required {
			out = append(out, "<"+f.Name+">")
		} else {
			out = append(out, "["+f.Name+"]")
		}
	}
	return strings.Join(out, " ")
}
