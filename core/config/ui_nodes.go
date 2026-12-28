package config

import "time"

// Settings › Nodes (web/src/nodes). What the machines do is in core/nodes and core/agent.

var UINodesEmulationPoll = NewDuration("ui.nodes.emulation_poll", time.Second, ui(Desc("Emulation progress refresh", "After you turn on emulation, how often the notice asks whether the machine is done."), Range(250, 60000), StepOf(250), UnitOf("ms"), IsAdvanced())...)
