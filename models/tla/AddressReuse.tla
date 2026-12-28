---------------------------- MODULE AddressReuse ----------------------------
(***************************************************************************)
(* One address of a VPC, or one number for the tunnels, and its owners one *)
(* after the other, without an end. Design 2026-12-28, section 6, "An      *)
(* address that gets a new owner".                                         *)
(*                                                                         *)
(* A host that is behind holds the address for the old owner: it gives the *)
(* new one the rights of the old one's groups, and sends packets for it to *)
(* the old one's host. So the address is free again only once every host   *)
(* that follows has confirmed that the old Endpoint is gone. A host        *)
(* without contact is not waited for.                                      *)
(*                                                                         *)
(* Everything is relative to now, so owners may come and go for ever:      *)
(*   own[h]  what h's OVN has of the address: "now" the present owner,     *)
(*           "old" an earlier one, or "none"                               *)
(*   ap, wd  what h has applied, and confirmed: a version with the last    *)
(*           removal (gone), and one since h was counted again (since)     *)
(* CutOff.tla has how the old owner itself is silenced. That comes before  *)
(* its Endpoint goes, and is taken for granted here.                       *)
(***************************************************************************)
EXTENDS Integers
CONSTANTS Hosts, Restarts, Restores, Mutation
ASSUME Mutation \in {"none", "givesAtOnce", "ovnsWord", "countsAtOnce", "chasesNewest",
                     "neverGivesUp", "waitsForTheLate", "claimsFromBackup"}
VARIABLES claim,  \* "used", "leaving" (its Endpoint is gone), "free"
          fol,    \* "yes", "was" (yes, for the leader before), "joining" (waited for), "no",
                  \* "after": heard of again after the last removal, which does not wait for it
          own, ap, wd, st, twice, left
vars == <<claim, fol, own, ap, wd, st, twice, left>>
Mut(m) == Mutation = m
Knows(g, s) == [gone |-> g, since |-> s]

Init ==
    /\ claim = "used" /\ fol = [h \in Hosts |-> "yes"] /\ own = [h \in Hosts |-> "now"]
    /\ ap = [h \in Hosts |-> Knows(TRUE, TRUE)] /\ wd = ap /\ st = [h \in Hosts |-> "ok"]
    /\ twice = FALSE /\ left = [restart |-> Restarts, restore |-> Restores]

Older(f) == [h \in Hosts |-> [f[h] EXCEPT !.gone = FALSE]]
\* The owner is gone, and was cut off or has let go. No version that anybody has says so yet.
Remove ==
    /\ claim = "used" /\ claim' = "leaving" /\ ap' = Older(ap) /\ wd' = Older(wd)
    /\ own' = [h \in Hosts |-> IF own[h] = "now" THEN "old" ELSE own[h]]
    /\ fol' = [h \in Hosts |-> IF fol[h] = "after" THEN "joining" ELSE fol[h]]
    /\ UNCHANGED <<st, twice, left>>
Free ==
    /\ claim = "leaving" /\ claim' = "free"
    /\ Mut("givesAtOnce") \/ \A h \in Hosts : fol[h] \in {"no", "after"} \/ wd[h].gone
    /\ UNCHANGED <<fol, own, ap, wd, st, twice, left>>
Give == claim = "free" /\ claim' = "used" /\ UNCHANGED <<fol, own, ap, wd, st, twice, left>>

GiveUp(h) ==
    /\ ~Mut("neverGivesUp") /\ claim = "leaving" /\ fol[h] \notin {"no", "after"} /\ ~wd[h].gone
    /\ fol' = [fol EXCEPT ![h] = "no"] /\ UNCHANGED <<claim, own, ap, wd, st, twice, left>>
\* It is heard of again. It counts once it confirmed a version from after this moment. That one
\* is fixed: it does not run away. What is removed from here on waits for it. What was removed
\* before does not, as that version has it. Else a host that comes and goes holds it up for ever.
Hear(h) ==
    /\ fol[h] = "no" /\ st[h] = "ok" /\ ~Mut("chasesNewest")
    /\ fol' = [fol EXCEPT ![h] = IF Mut("countsAtOnce") THEN "yes" ELSE IF Mut("waitsForTheLate") THEN "joining" ELSE "after"]
    /\ ap' = [ap EXCEPT ![h].since = FALSE] /\ wd' = [wd EXCEPT ![h].since = FALSE]
    /\ UNCHANGED <<claim, own, st, twice, left>>
Count(h) ==
    /\ \/ fol[h] \in {"joining", "after", "was"} /\ wd[h].since
       \/ Mut("chasesNewest") /\ fol[h] # "yes" /\ wd[h].gone
    /\ fol' = [fol EXCEPT ![h] = "yes"] /\ UNCHANGED <<claim, own, ap, wd, st, twice, left>>

NoWord(f) == [h \in Hosts |-> Knows(FALSE, FALSE)]
Restart ==
    /\ left.restart > 0 /\ left' = [left EXCEPT !.restart = @ - 1]
    /\ fol' = [h \in Hosts |-> IF fol[h] \in {"yes", "was"} THEN "was" ELSE "joining"]
    /\ ap' = [h \in Hosts |-> [ap[h] EXCEPT !.since = FALSE]] /\ wd' = [h \in Hosts |-> [wd[h] EXCEPT !.since = FALSE]]
    /\ UNCHANGED <<claim, own, st, twice>>
\* The claims come back from a backup. What is in use is read from the cells and from central,
\* before anything is given out. What is not has to be confirmed anew. The mutation takes the
\* claim of the backup for true, which may be free.
Restore ==
    /\ left.restore > 0 /\ left' = [left EXCEPT !.restore = @ - 1]
    /\ claim' = IF Mut("claimsFromBackup") THEN "free" ELSE IF claim = "used" THEN "used" ELSE "leaving"
    /\ twice' = (Mut("claimsFromBackup") /\ claim = "used")
    /\ ap' = NoWord(ap) /\ wd' = NoWord(wd)
    /\ fol' = [h \in Hosts |-> IF fol[h] \in {"yes", "was"} THEN "was" ELSE "joining"]
    /\ UNCHANGED <<own, st>>

Apply(h) ==
    /\ st[h] = "ok" /\ own' = [own EXCEPT ![h] = IF claim = "used" THEN "now" ELSE "none"]
    /\ ap' = [ap EXCEPT ![h] = Knows(TRUE, TRUE)] /\ <<own', ap'>> # <<own, ap>>
    /\ UNCHANGED <<claim, fol, wd, st, twice, left>>
Say(h) ==
    /\ st[h] = "ok"
    /\ wd' = [wd EXCEPT ![h] = IF Mut("ovnsWord") THEN Knows(TRUE, TRUE)
                               ELSE Knows(@.gone \/ ap[h].gone, @.since \/ ap[h].since)] /\ wd' # wd
    /\ UNCHANGED <<claim, fol, own, ap, st, twice, left>>
Away(h) == st[h] = "ok" /\ st' = [st EXCEPT ![h] = "away"] /\ UNCHANGED <<claim, fol, own, ap, wd, twice, left>>
Back(h) == st[h] = "away" /\ st' = [st EXCEPT ![h] = "ok"] /\ UNCHANGED <<claim, fol, own, ap, wd, twice, left>>

Next == \/ Remove \/ Free \/ Give \/ Restart \/ Restore
        \/ \E h \in Hosts : GiveUp(h) \/ Hear(h) \/ Count(h) \/ Apply(h) \/ Say(h) \/ Away(h) \/ Back(h)
Spec == Init /\ [][Next]_vars
FairSpec ==
    /\ Spec /\ WF_vars(Free) /\ WF_vars(Give)
    /\ \A h \in Hosts : WF_vars(GiveUp(h)) /\ WF_vars(Hear(h)) /\ WF_vars(Count(h)) /\ WF_vars(Apply(h)) /\ WF_vars(Say(h))

\* No receiver that follows takes the new owner for the old one, nor sends to the old one's host.
NoOldRights == claim = "used" => \A h \in Hosts : fol[h] \in {"yes", "was"} => own[h] # "old"
OneOwner == ~twice
\* An address becomes free in the end, whoever is away.
FreeAgain == (claim = "leaving") ~> (claim # "leaving")
\* A host that works counts again in the end, unless it is so slow that it is given up for ever.
CountsAgain == \A h \in Hosts :
    (<>[](st[h] = "ok") /\ <>[][~GiveUp(h)]_vars) => <>[](fol[h] = "yes")
=============================================================================
