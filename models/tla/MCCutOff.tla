------------------------------ MODULE MCCutOff ------------------------------
(* Which runs there are. v is a VM with up to two runs, w another VM on v's first host, and *)
(* x one that gets v's network interface.                                                   *)
EXTENDS CutOff
Of(a, b, c, d) == [r \in Runs |-> CASE r = "v1" -> a [] r = "v2" -> b [] r = "w1" -> c [] r = "x1" -> d]
MCVM == Of("v", "v", "w", "x")
MCEp == Of(1, 2, 1, 1)
MCAt == Of("h1", "h2", "h1", "h2")
MCNic == Of("v", "v", "w", "v")
=============================================================================
