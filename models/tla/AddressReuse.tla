---------------------------- MODULE AddressReuse ----------------------------
(***************************************************************************)
(* One address of a VPC, or one number for the tunnels, and its owners one *)
(* after the other, without an end. Design 2026-12-28, section 6, "An      *)
(* address that gets a new owner".                                         *)
(*                                                                         *)
(* A host that is behind holds the address for the old owner: it gives the *)
(* new one the rights of the old one's groups, and sends packets for it to *)
(* the old one's host. So the address is free again only once each host    *)
(* has confirmed that the old Endpoint is gone. A host without contact, or *)
(* one that says itself that it is not ready, is not waited for. That is   *)
(* noted with the host: it counts, and gets a VM, only once it has caught  *)
(* up with that version.                                                   *)
(*                                                                         *)
(* A restart of the provider, or another leader, is no step here: all but  *)
(* the contact is on record, and to lose that is a step anyway.            *)
(*                                                                         *)
(* Everything is relative to now, so owners may come and go for ever:      *)
(*   own[h]   what h's OVN has of the address: "now" the present owner,    *)
(*            "old" an earlier one, or "none"                              *)
(*   note[h]  "this": not waited for at the last removal; "before": at an  *)
(*            earlier one; or "no"                                         *)
(*   ap, wd   what h has applied, and confirmed: a version with the last   *)
(*            removal (gone), and one with the removal that is noted from  *)
(*            before (before)                                              *)
(* CutOff.tla has how the old owner itself is silenced. That comes before  *)
(* its Endpoint goes, and is taken for granted here. A network interface   *)
(* that passes to another VM keeps its address and number: that is no      *)
(* removal.                                                                *)
(***************************************************************************)
EXTENDS Integers
CONSTANTS Hosts, Restores, Mutation
ASSUME Mutation \in {"none", "givesAtOnce", "ovnsWord", "countsAtOnce", "chasesNewest",
                     "neverGivesUp", "skipsSilently", "keepsHosts"}
VARIABLES claim,  \* "used", "leaving" (its Endpoint is gone), "free"
          near,   \* the hosts with contact that say that they are ready, as the provider sees it
          note, own, ap, wd, st, left
vars == <<claim, near, note, own, ap, wd, st, left>>
Mut(m) == Mutation = m
Knows(g, b) == [gone |-> g, before |-> b]

Init ==
    /\ claim = "used" /\ near = Hosts /\ note = [h \in Hosts |-> "no"] /\ own = [h \in Hosts |-> "now"]
    /\ ap = [h \in Hosts |-> Knows(TRUE, TRUE)] /\ wd = ap /\ st = [h \in Hosts |-> "ok"]
    /\ left = Restores

\* The owner is gone, and was cut off or has let go. No version that anybody has says so yet.
Older(f) == [h \in Hosts |-> Knows(FALSE, IF note[h] = "this" THEN f[h].gone ELSE f[h].before)]
Remove ==
    /\ claim = "used" /\ claim' = "leaving" /\ ap' = Older(ap) /\ wd' = Older(wd)
    /\ note' = [h \in Hosts |-> IF note[h] = "this" THEN "before" ELSE note[h]]
    /\ own' = [h \in Hosts |-> IF own[h] = "now" THEN "old" ELSE own[h]]
    /\ UNCHANGED <<near, st, left>>
\* It is not waited for, and that is on record before the address is free.
Skip(h) ==
    /\ claim = "leaving" /\ h \notin near /\ ~wd[h].gone /\ note[h] # "this"
    /\ ~Mut("neverGivesUp") /\ ~Mut("skipsSilently")
    /\ note' = [note EXCEPT ![h] = "this"] /\ UNCHANGED <<claim, near, own, ap, wd, st, left>>
Free ==
    /\ claim = "leaving" /\ claim' = "free"
    /\ \/ Mut("givesAtOnce")
       \/ \A h \in Hosts : wd[h].gone \/ note[h] = "this" \/ (Mut("skipsSilently") /\ h \notin near)
    /\ UNCHANGED <<near, note, own, ap, wd, st, left>>
Give == claim = "free" /\ claim' = "used" /\ UNCHANGED <<near, note, own, ap, wd, st, left>>

\* A limit may be over at any time, also for a host that works.
Lose(h) == h \in near /\ near' = near \ {h} /\ UNCHANGED <<claim, note, own, ap, wd, st, left>>
Hear(h) == h \notin near /\ st[h] = "ok" /\ near' = near \cup {h} /\ UNCHANGED <<claim, note, own, ap, wd, st, left>>

\* The claims come back from a backup, and are taken for true: a VM that is newer than the backup may
\* have an address that is free there, or that has another owner. No host takes part until it has a
\* version from after the restore. So each gets a note, whatever the backup says. The mutation takes
\* the hosts of the backup for true as well.
Restore ==
    /\ left > 0 /\ left' = left - 1
    /\ \E same \in BOOLEAN :
        /\ claim' \in {"used", "leaving", "free"} /\ (same => claim = "used" /\ claim' = "used")
        /\ own' = [h \in Hosts |-> IF own[h] = "now" /\ ~same THEN "old" ELSE own[h]]
    /\ IF Mut("keepsHosts") THEN UNCHANGED <<ap, wd, note>>
       ELSE ap' = [h \in Hosts |-> Knows(FALSE, FALSE)] /\ wd' = ap' /\ note' = [h \in Hosts |-> "before"]
    /\ UNCHANGED <<near, st>>

Apply(h) ==
    /\ st[h] = "ok" /\ own' = [own EXCEPT ![h] = IF claim = "used" THEN "now" ELSE "none"]
    /\ ap' = [ap EXCEPT ![h] = Knows(TRUE, TRUE)] /\ <<own', ap'>> # <<own, ap>>
    /\ UNCHANGED <<claim, near, note, wd, st, left>>
Say(h) ==
    /\ st[h] = "ok"
    /\ wd' = [wd EXCEPT ![h] = IF Mut("ovnsWord") THEN Knows(TRUE, TRUE)
                               ELSE Knows(@.gone \/ ap[h].gone, @.before \/ ap[h].before)] /\ wd' # wd
    /\ UNCHANGED <<claim, near, note, own, ap, st, left>>
Away(h) == st[h] = "ok" /\ st' = [st EXCEPT ![h] = "away"] /\ UNCHANGED <<claim, near, note, own, ap, wd, left>>
Back(h) == st[h] = "away" /\ st' = [st EXCEPT ![h] = "ok"] /\ UNCHANGED <<claim, near, note, own, ap, wd, left>>

Next == \/ Remove \/ Free \/ Give \/ Restore
        \/ \E h \in Hosts : Skip(h) \/ Lose(h) \/ Hear(h) \/ Apply(h) \/ Say(h) \/ Away(h) \/ Back(h)
Spec == Init /\ [][Next]_vars
\* A host may come and go for ever. The provider notes it at one of the times when it is gone, and
\* the note stays. A sign of life and the word of what is applied are one write, so a host that is
\* heard of again and again also gets to say it.
FairSpec ==
    /\ Spec /\ WF_vars(Free) /\ WF_vars(Give)
    /\ \A h \in Hosts : SF_vars(Skip(h)) /\ WF_vars(st[h] = "away" /\ Lose(h)) /\ WF_vars(Hear(h))
                        /\ SF_vars(Apply(h)) /\ SF_vars(Say(h))

CaughtUp(h) == CASE note[h] = "no" -> TRUE [] note[h] = "this" -> wd[h].gone [] note[h] = "before" -> wd[h].before
Counts(h) == h \in near /\ IF Mut("countsAtOnce") THEN TRUE ELSE IF Mut("chasesNewest") THEN wd[h].gone ELSE CaughtUp(h)

\* No host that counts takes the new owner for the old one, nor sends to the old one's host.
NoOldRights == claim = "used" => \A h \in Hosts : Counts(h) => own[h] # "old"
\* An address becomes free in the end, whoever is away, or comes and goes.
FreeAgain == (claim = "leaving") ~> (claim # "leaving")
\* A host that works counts again in the end, whatever others change meanwhile.
CountsAgain == \A h \in Hosts : (<>[](st[h] = "ok") /\ <>[][~Lose(h)]_vars) => <>[]Counts(h)
=============================================================================
