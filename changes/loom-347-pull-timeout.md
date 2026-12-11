### Fixed

- The Docker plugin no longer counts the agent image download against a new machine's 10 minutes (LOOM-347). The pull gets 30 minutes of its own, as long as the server already waited out a pull in progress, so a first machine on a connection slower than about 8 Mbit/s no longer fails with `unavailable: cancelled`. A pull that runs out says so: `the agent image … didn't finish downloading within 30m0s`, and a making that runs out of its 10 minutes says that instead of `cancelled`.
