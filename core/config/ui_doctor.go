package config

import "time"

// Settings for the setup wizard's host/reachability steps and the doctor page
// (agent install). After changing this file run `bun run gen:settings` in web/.

var (
	UISetupChipStagger    = NewDuration("ui.setup.chip_stagger", 35*time.Millisecond, ui(Desc("Host chip stagger", "Delay between one host chip appearing and the next in the setup wizard."), Range(0, 300), StepOf(5), UnitOf("ms"), IsAdvanced())...)
	UISetupDNSCheckDelay  = NewDuration("ui.setup.dns_check_delay", 600*time.Millisecond, ui(Desc("Setup DNS test delay", "The setup wizard tests a domain's DNS once you pause typing for this long."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UISetupDoctorStale    = NewDuration("ui.setup.doctor_stale", time.Minute, ui(Desc("Reuse host checks for", "How long the setup wizard reuses a host or network check result when you move between steps, before running it again."), Range(0, 600000), StepOf(5000), UnitOf("ms"), IsAdvanced())...)
	UIDoctorDNSCheckDelay = NewDuration("ui.doctor.dns_check_delay", 600*time.Millisecond, ui(Desc("Doctor DNS test delay", "The doctor page runs the DNS checks for a domain once you pause typing for this long."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIDoctorClockTick     = NewDuration("ui.doctor.clock_tick", 15*time.Second, ui(Desc("“Checked … ago” refresh", "How often the doctor page refreshes the time since the last check."), Range(1000, 300000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
)
