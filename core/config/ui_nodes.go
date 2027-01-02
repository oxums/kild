package config

import "time"

// Settings › Nodes (web/src/nodes). What the machines do is in core/nodes and core/agent.

var UINodesEmulationPoll = NewDuration("ui.nodes.emulation_poll", time.Second, ui(Desc("Machine progress refresh", "After you turn on emulation or change a machine's swap file, how often the notice asks whether the machine is done."), Range(250, 60000), StepOf(250), UnitOf("ms"), IsAdvanced())...)

var UINodesTailnetSearch = NewInt("ui.nodes.tailnet_search_from", 6, ui(Desc("Search tailnet machines from", "Add a node lists the machines of your tailnet. A search field appears above them once there are more than this many."), Range(0, 500), ZeroMeans("Always"), IsAdvanced())...)

var UINodesOfferBuilds = NewBool("ui.nodes.offer_builds", true, ui(Desc("Offer builds on nodes", "The card on the Nodes page while every image is built on the server and a node could take that over. It goes once a node may build, and when you hide it."))...)

var UIBuildsMachinesRefresh = NewDuration("ui.builds.machines_refresh", 5*time.Second, ui(Desc("Build elsewhere refresh", "While Build elsewhere is open, how often it looks again at what each machine has free."), Range(1000, 60000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)

// The editor of what a node needs to have (web/src/needs).
var (
	UINodesMatchRefresh  = NewDuration("ui.nodes.match_refresh", 5*time.Second, ui(Desc("Nodes that fit: refresh", "Where you say what a node needs to have, how often it looks again which nodes have that now."), Range(1000, 300000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UINodesMatchDelay    = NewDuration("ui.nodes.match_delay", 250*time.Millisecond, ui(Desc("Nodes that fit: delay", "How long after your last change it looks which nodes fit."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UINodesMatchReasons  = NewInt("ui.nodes.match_reasons", 4, ui(Desc("Nodes that fit: reasons", "How many nodes it lists with the reason they fit or not. The others are one click away."), Range(1, 100), IsAdvanced())...)
	UINodesNewNeedMemory = NewString("ui.nodes.new_need_memory", "1 GB", ui(Desc("New need: memory", "What a new need for memory asks for, until you change it."), IsAdvanced())...)
	UINodesNewNeedCores  = NewString("ui.nodes.new_need_cores", "1", ui(Desc("New need: cores", "The same for a processor."), IsAdvanced())...)
	UINodesNewNeedDisk   = NewString("ui.nodes.new_need_disk", "10 GB", ui(Desc("New need: disk", "The same for a disk."), IsAdvanced())...)
	UINodesNewNeedLoad   = NewInt("ui.nodes.new_need_load", 70, ui(Desc("New need: load", "The same for how busy a processor may be."), Range(1, 100), UnitOf("%"), IsAdvanced())...)
)
