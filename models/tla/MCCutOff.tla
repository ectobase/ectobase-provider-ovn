------------------------------ MODULE MCCutOff ------------------------------
(* Which runs there are. v is a VM with up to two runs, w another VM on v's first host. *)
EXTENDS CutOff
Of(a, b, c) == [r \in Runs |-> CASE r = "v1" -> a [] r = "v2" -> b [] r = "w1" -> c]
MCVM == Of("v", "v", "w")
MCEp == Of(1, 2, 1)
MCAt == Of("h1", "h2", "h1")
=============================================================================
