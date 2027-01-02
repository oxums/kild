package config

import "time"

// Settings › Nodes (web/src/nodes). What the machines do is in core/nodes and core/agent.

var UINodesEmulationPoll = NewDuration("ui.nodes.emulation_poll", time.Second, ui(Desc("Machine progress refresh", "After you turn on emulation or change a machine's swap file, how often the notice asks whether the machine is done."), Range(250, 60000), StepOf(250), UnitOf("ms"), IsAdvanced())...)

var UINodesTailnetSearch = NewInt("ui.nodes.tailnet_search_from", 6, ui(Desc("Search tailnet machines from", "Add a node lists the machines of your tailnet. A search field appears above them once there are more than this many."), Range(0, 500), ZeroMeans("Always"), IsAdvanced())...)

var UINodesOfferBuilds = NewBool("ui.nodes.offer_builds", true, ui(Desc("Offer builds on nodes", "The card on the Nodes page while every image is built on the server and a node could take that over. It goes once a node may build, and when you hide it."))...)

var UIBuildsMachinesRefresh = NewDuration("ui.builds.machines_refresh", 5*time.Second, ui(Desc("Build elsewhere refresh", "While Build elsewhere is open, how often it looks again at what each machine has free."), Range(1000, 60000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
