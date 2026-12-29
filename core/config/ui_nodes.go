package config

import "time"

// Settings › Nodes (web/src/nodes). What the machines do is in core/nodes and core/agent.

var UINodesEmulationPoll = NewDuration("ui.nodes.emulation_poll", time.Second, ui(Desc("Emulation progress refresh", "After you turn on emulation, how often the notice asks whether the machine is done."), Range(250, 60000), StepOf(250), UnitOf("ms"), IsAdvanced())...)

var UINodesOfferBuilds = NewBool("ui.nodes.offer_builds", true, ui(Desc("Offer builds on nodes", "The card on the Nodes page while every image is built on the server and a node could take that over. It goes once a node may build, and when you hide it."))...)
