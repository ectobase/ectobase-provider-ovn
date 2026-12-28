------------------------------- MODULE CutOff -------------------------------
(***************************************************************************)
(* How a run of a VM is cut off from the network, when each host has an    *)
(* OVN of its own and follows the provider's state at its own pace.        *)
(* Design 2026-12-28, section 6 (cited as [d6], and so on).                *)
(*                                                                         *)
(* The fact that all of this is about: a receiving host believes whatever  *)
(* host a packet comes from, as long as that host is in its list. It       *)
(* cannot tell which VM on that host sent it. So an old run is silent only *)
(* if its own host closed the port (step 1), or if the receiver has taken  *)
(* the whole host out of its list (step 2).                                *)
(*                                                                         *)
(*   db      the provider's etcd: who takes part, where a run may be on    *)
(*           the network, the Fences, and what the hosts have confirmed    *)
(*   fol     the leader's memory: which receivers it counts as following   *)
(*   pend    a host is taken back in: decided, the write not yet landed.   *)
(*           It may be one of a deposed leader                             *)
(*   gate    after etcd came back from a backup: closed until the cells    *)
(*           were asked                                                    *)
(*   cell    what the cells know of each run. It is not in that etcd       *)
(*   port, nb, ap, st   on the hosts: a run's port, the hosts that Open    *)
(*           vSwitch takes packets from, whose drop that includes, health  *)
(*                                                                         *)
(* No numbers for versions: that a host applied, or confirmed, a version   *)
(* that has the present drop of x is "x \in ap[h]", or "x \in db.wd[h]".   *)
(* A new drop of x takes x out of all of them, as any older version does   *)
(* not have it. A host always applies the newest version. That it applies  *)
(* one in between is the same as to apply it when it was the newest.       *)
(*                                                                         *)
(* No time: what a limit allows may happen at any moment. So whatever      *)
(* holds here does not depend on how a limit is set.                       *)
(***************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS Hosts, Runs,
          VM, Ep, At,   \* of each run: its VM, its epoch, its host
          Movers,       \* runs that come as the target of a live move
          Rule,         \* a Fence that relies on step 2 is answered once the drop is
                        \* "recorded", or once each following receiver "confirmed" it
          Faults,       \* of "silent", "stuck", "dead"
          Restarts,     \* how often the provider restarts, or changes its leader
          Restores,     \* how often its etcd comes back from a backup
          Mutation
Mutations == {"none", "byTime", "ovnsWord", "saysFirst", "backTooEarly", "backOnOldFacts",
              "leansSilently", "forgetsSource", "openAtAttach", "staleList", "forgetsClosed",
              "servesAtOnce", "answersUnasked", "numbersGoOn", "neverGivesUp"}
ASSUME /\ Rule \in {"recorded", "confirmed"} /\ Mutation \in Mutations
       /\ Movers \subseteq Runs /\ Faults \subseteq {"silent", "stuck", "dead"}

VARIABLES db, fol, pend, gate, cell, bk, port, nb, ap, st, left
prov == <<db, fol, pend, gate>>
host == <<port, nb, ap, st>>
vars == <<db, fol, pend, gate, cell, bk, port, nb, ap, st, left>>

Mut(m) == Mutation = m
Senders == {At[r] : r \in Runs}          \* only these can ever be dropped
Out(d) == Senders \ d.in
None == "none"
On(h) == {r \in Runs : At[r] = h}
Before(r) == {q \in Runs : VM[q] = VM[r] /\ Ep[q] < Ep[r]}

Init ==
    /\ db = [in |-> Senders, for |-> [h \in Senders |-> {}], pl |-> [r \in Runs |-> None],
             fen |-> [r \in Runs |-> "no"], clo |-> {}, wd |-> [h \in Hosts |-> {}]]
    /\ fol = [h \in Hosts |-> "yes"] /\ pend = [h |-> None, ok |-> FALSE] /\ gate = "open"
    /\ cell = [r \in Runs |-> None] /\ bk = <<>>
    /\ port = [r \in Runs |-> None] /\ nb = [h \in Hosts |-> Senders] /\ ap = [h \in Hosts |-> {}]
    /\ st = [h \in Hosts |-> "ok"] /\ left = [restart |-> Restarts, restore |-> Restores]

-----------------------------------------------------------------------------
(* Core's calls, by way of a cell.                                          *)

\* On the host. The port is made, and stays closed.
Attach(r) ==
    /\ port[r] = None /\ st[At[r]] = "ok" /\ cell[r] # "ended"
    /\ port' = [port EXCEPT ![r] = IF Mut("openAtAttach") THEN "open" ELSE "tap"]
    /\ UNCHANGED <<prov, cell, bk, nb, ap, st, left>>

Serves == gate = "open"
Refused(r) == db.fen[r] # "no" \/ db.pl[r] = "shut"
\* Only once every earlier run is over, or beside it as the target of a move.
\* A host that is dropped takes no new one.
Commit(r) ==
    /\ Serves /\ port[r] # None /\ db.pl[r] = None /\ ~Refused(r) /\ At[r] \in db.in
    /\ \/ r \notin Movers /\ (\A q \in Before(r) : db.fen[q] = "ok") /\ cell' = [cell EXCEPT ![r] = "on"]
       \/ r \in Movers /\ (\E q \in Before(r) : db.pl[q] = "on") /\ cell' = [cell EXCEPT ![r] = "target"]
    /\ db' = [db EXCEPT !.pl[r] = cell'[r]]
    /\ UNCHANGED <<fol, pend, gate, bk, host, left>>

\* The target becomes the place, in one write with the end of the source. The source
\* is not yet known to be closed, and that stays on record.
Promote(r) ==
    /\ Serves /\ db.pl[r] = "target"
    /\ LET old == {q \in Before(r) : db.pl[q] = "on"} IN
       /\ db' = [db EXCEPT !.pl = [q \in Runs |-> IF q = r THEN "on" ELSE IF q \in old THEN "shut" ELSE @[q]]]
       /\ cell' = [q \in Runs |-> IF q = r THEN "on" ELSE IF q \in old THEN "left" ELSE cell[q]]
    /\ UNCHANGED <<fol, pend, gate, bk, host, left>>

\* A Fence, or a Withdraw, of one run. What was never on the network is over at once: its
\* port was never open, and its Commit is refused from now on. After a restore the record may
\* lack a Commit, so nothing is answered from it before the cells were asked.
End(r, how) ==
    /\ gate # "closed" \/ Mut("answersUnasked")
    /\ \/ db.fen[r] = "no" \/ (how = "asked" /\ db.fen[r] = "withdraw")
    /\ how = "asked" \/ cell[r] # None      \* only a Fence is for what nobody committed
    /\ LET never == db.pl[r] \in {None, "target"} \/ (Mut("forgetsSource") /\ db.pl[r] = "shut") IN
       /\ db' = [db EXCEPT !.pl[r] = "shut", !.fen[r] = IF never THEN "ok" ELSE how]
       /\ cell' = [cell EXCEPT ![r] = IF never THEN "ended" ELSE @]
    /\ UNCHANGED <<fol, pend, gate, bk, host, left>>

-----------------------------------------------------------------------------
(* The provider.                                                            *)

ToCut(d) == {r \in Runs : d.fen[r] \in {"asked", "again"} /\ r \notin d.clo}
\* A new drop of x: no version that somebody applied has it.
Dropped(d, x) == [d EXCEPT !.in = @ \ {x}, !.for[x] = {r \in On(x) : d.pl[r] = "shut" /\ r \notin d.clo},
                           !.wd = [h \in Hosts |-> @[h] \ {x}]]
Touched(x) == pend' = IF pend.h = x THEN [pend EXCEPT !.ok = FALSE] ELSE pend

\* Step 2 begins when the limit is over: at any time.
Drop(x) ==
    /\ x \in db.in /\ \E r \in ToCut(db) : At[r] = x
    /\ db' = Dropped(db, x) /\ Touched(x)
    /\ ap' = IF Mut("numbersGoOn") /\ left.restore < Restores THEN ap ELSE [h \in Hosts |-> ap[h] \ {x}]
    /\ UNCHANGED <<fol, gate, cell, bk, port, nb, st, left>>

\* The host is dropped already, for another run. The Fence relies on that, and says so in
\* the record of the host: a write that a decision to take it back in does not survive.
Lean(r) ==
    /\ r \in ToCut(db) /\ At[r] \notin db.in /\ r \notin db.for[At[r]]
    /\ db' = [db EXCEPT !.for[At[r]] = @ \cup {r}] /\ Touched(At[r])
    /\ UNCHANGED <<fol, gate, cell, bk, host, left>>

Heard(q, x) == fol[q] = "no" \/ x \in db.wd[q]
CutByDrop(r) ==
    LET x == At[r] IN
    /\ x \notin db.in /\ (r \in db.for[x] \/ Mut("leansSilently"))
    /\ Rule = "recorded" \/ \A q \in Hosts \ {x} : Heard(q, x)
\* The answer to the Fence. A Withdraw is answered by the same facts, but drops nobody.
Answer(r) ==
    /\ Serves /\ db.fen[r] \in {"asked", "withdraw"}
    /\ r \in db.clo \/ CutByDrop(r) \/ Mut("byTime")
    /\ db' = [db EXCEPT !.fen[r] = "ok"] /\ cell' = [cell EXCEPT ![r] = "ended"]
    /\ UNCHANGED <<fol, pend, gate, bk, host, left>>

\* The receiver does not confirm, and the limit is over: nobody waits for it any more.
\* It keeps its last state, which the contract allows.
GiveUp(q) ==
    /\ ~Mut("neverGivesUp") /\ fol[q] # "no" /\ \E x \in Out(db) \ {q} : x \notin db.wd[q]
    /\ fol' = [fol EXCEPT ![q] = "no"]
    /\ UNCHANGED <<db, pend, gate, cell, bk, host, left>>
\* It follows again once it confirmed a version with every drop that stands.
Follows(q) ==
    /\ fol[q] # "yes" /\ gate = "open" /\ Out(db) \ {q} \subseteq db.wd[q]
    /\ fol' = [fol EXCEPT ![q] = "yes"]
    /\ UNCHANGED <<db, pend, gate, cell, bk, host, left>>

\* A dropped host is taken back in: it closed all that it was dropped for, and is up to
\* date. Two records (the host's word, and its entry) make two steps.
Decide(h) ==
    /\ h \notin db.in /\ pend.h = None /\ gate = "open"
    /\ db.for[h] \subseteq db.clo \/ Mut("backTooEarly")
    /\ Out(db) \ {h} \subseteq db.wd[h] \/ Mut("backTooEarly")
    /\ pend' = [h |-> h, ok |-> TRUE]
    /\ UNCHANGED <<db, fol, gate, cell, bk, host, left>>
Land ==
    /\ pend.h # None /\ pend' = [h |-> None, ok |-> FALSE]
    /\ db' = IF pend.ok \/ (Mut("backOnOldFacts") /\ pend.h \notin db.in)
             THEN [db EXCEPT !.in = @ \cup {pend.h}, !.for[pend.h] = {}] ELSE db
    /\ UNCHANGED <<fol, gate, cell, bk, host, left>>

\* Another leader. All that it knows is in db. It does not know who follows, so it waits
\* for everybody at first. "was" is for the properties: the leader before had its word.
Afresh(f) == [h \in Hosts |-> IF f[h] \in {"yes", "was"} THEN "was" ELSE "unknown"]
Restart ==
    /\ left.restart > 0 /\ left' = [left EXCEPT !.restart = @ - 1]
    /\ fol' = Afresh(fol)
    /\ UNCHANGED <<db, pend, gate, cell, bk, host>>

-----------------------------------------------------------------------------
(* The provider's etcd comes back from a backup.                            *)

\* The mutation staleList also needs an old state: a replica that is behind.
Backup ==
    /\ Restores > 0 \/ Mut("staleList")
    /\ bk = <<>> /\ bk' = <<db>> /\ UNCHANGED <<prov, cell, host, left>>
\* Versions are counted anew under a name of their own, so no word from before counts:
\* not one in the backup, and not one that a host still sends.
Restore ==
    /\ left.restore > 0 /\ bk # <<>> /\ left' = [left EXCEPT !.restore = @ - 1]
    /\ db' = [bk[1] EXCEPT !.wd = [h \in Hosts |-> {}]]
    /\ ap' = [h \in Hosts |-> IF Mut("numbersGoOn") THEN Senders \ {h} ELSE {}]
    /\ gate' = IF Mut("servesAtOnce") THEN "open" ELSE "closed"
    /\ fol' = Afresh(fol) /\ pend' = [h |-> None, ok |-> FALSE]
    /\ UNCHANGED <<cell, bk, port, nb, st>>
\* The cells say which runs there are and which are over. Each that is over is cut off once more.
AskCells ==
    /\ gate = "closed" /\ gate' = "asked"
    /\ db' = [db EXCEPT
         !.pl = [r \in Runs |-> IF cell[r] \in {"left", "ended"} THEN "shut" ELSE IF @[r] = "shut" THEN "shut" ELSE cell[r]],
         !.fen = [r \in Runs |-> IF cell[r] = "ended" THEN IF @[r] = "ok" THEN "ok" ELSE "again" ELSE @[r]]]
    /\ UNCHANGED <<fol, pend, cell, bk, host, left>>
\* Until then no host gets anything but the order to close a port. Receivers go by what
\* they have, and that has the old drops.
OpenGate ==
    /\ gate = "asked" /\ gate' = "open"
    /\ \A r \in Runs : db.fen[r] = "again" => r \in db.clo \/ (At[r] \notin db.in /\ r \in db.for[At[r]])
    /\ db' = [db EXCEPT !.fen = [r \in Runs |-> IF @[r] = "again" THEN "ok" ELSE @[r]]]
    /\ UNCHANGED <<fol, pend, cell, bk, host, left>>

-----------------------------------------------------------------------------
(* The hosts. "stuck": the agent works, but OVN or Open vSwitch does not.   *)

\* The port opens only for the host, and the run, that the provider's state names.
MayOpen(r) == \/ db.pl[r] = "on"
              \/ Mut("staleList") /\ bk # <<>> /\ bk[1].pl[r] = "on"
Open(r) ==
    /\ st[At[r]] = "ok" /\ gate = "open" /\ MayOpen(r)
    /\ port[r] = "tap" \/ (Mut("forgetsClosed") /\ port[r] = "closed" /\ cell[r] # None)
    /\ port' = [port EXCEPT ![r] = "open"]
    /\ UNCHANGED <<prov, cell, bk, nb, ap, st, left>>
\* Step 1. The tap goes down, that is written down on the host, and then confirmed by the
\* name of the attachment. It needs neither OVN nor Open vSwitch.
Close(r) ==
    /\ st[At[r]] \in {"ok", "stuck"} /\ r \notin db.clo
    /\ db.pl[r] = "shut" \/ (At[r] \in Senders /\ r \in db.for[At[r]])
    /\ port' = IF Mut("saysFirst") THEN port ELSE [port EXCEPT ![r] = "closed"]
    /\ db' = [db EXCEPT !.clo = @ \cup {r}]
    /\ UNCHANGED <<fol, pend, gate, cell, bk, nb, ap, st, left>>
CloseLate(r) ==
    /\ Mut("saysFirst") /\ st[At[r]] = "ok" /\ r \in db.clo /\ port[r] \in {"tap", "open"}
    /\ port' = [port EXCEPT ![r] = "closed"] /\ UNCHANGED <<prov, cell, bk, nb, ap, st, left>>

\* The list of hosts takes effect in the kernel, with the flows that it remembers.
Apply(h) ==
    /\ st[h] = "ok" /\ gate = "open"
    /\ \/ nb' = [nb EXCEPT ![h] = db.in] /\ ap' = [ap EXCEPT ![h] = Out(db)]
       \/ Mut("staleList") /\ bk # <<>> /\ nb' = [nb EXCEPT ![h] = bk[1].in] /\ ap' = [ap EXCEPT ![h] = {}]
    /\ <<nb', ap'>> # <<nb, ap>>
    /\ UNCHANGED <<prov, cell, bk, port, st, left>>
Say(h) ==
    /\ st[h] = "ok" /\ gate = "open"
    /\ LET w == IF Mut("ovnsWord") THEN Out(db) ELSE ap[h] IN
       w # db.wd[h] /\ ~(w \subseteq db.wd[h]) /\ db' = [db EXCEPT !.wd[h] = @ \cup w]
    /\ UNCHANGED <<fol, pend, gate, cell, bk, host, left>>

Fail(h) ==
    \E f \in Faults :
        /\ st[h] # f /\ st[h] # "dead" /\ st' = [st EXCEPT ![h] = f]
        /\ IF f = "dead"  \* nothing of it is left: the VMs, their ports, what Open vSwitch had
           THEN /\ port' = [r \in Runs |-> IF At[r] = h /\ port[r] # None THEN "closed" ELSE port[r]]
                /\ nb' = [nb EXCEPT ![h] = {}] /\ ap' = [ap EXCEPT ![h] = {}]
           ELSE UNCHANGED <<port, nb, ap>>
        /\ UNCHANGED <<prov, cell, bk, left>>
Back(h) == st[h] # "ok" /\ st' = [st EXCEPT ![h] = "ok"] /\ UNCHANGED <<prov, cell, bk, port, nb, ap, left>>

-----------------------------------------------------------------------------
Provider ==
    \/ \E x \in Senders : Drop(x) \/ Decide(x)
    \/ \E r \in Runs : Lean(r) \/ Answer(r)
    \/ \E q \in Hosts : GiveUp(q) \/ Follows(q)
    \/ Land \/ AskCells \/ OpenGate
Next ==
    \/ \E r \in Runs : Attach(r) \/ Commit(r) \/ Promote(r) \/ End(r, "asked") \/ End(r, "withdraw")
    \/ Provider \/ Restart \/ Backup \/ Restore
    \/ \E r \in Runs : Open(r) \/ Close(r) \/ CloseLate(r)
    \/ \E h \in Hosts : Apply(h) \/ Say(h) \/ Fail(h) \/ Back(h)
Spec == Init /\ [][Next]_vars
\* No host has to come back, and no call of core has to come.
FairSpec ==
    /\ Spec /\ WF_vars(Land) /\ WF_vars(AskCells) /\ WF_vars(OpenGate)
    /\ \A x \in Senders : WF_vars(Drop(x)) /\ SF_vars(Decide(x))
    /\ \A r \in Runs : WF_vars(Lean(r)) /\ WF_vars(Answer(r)) /\ WF_vars(Close(r)) /\ WF_vars(Open(r))
    /\ \A h \in Hosts : WF_vars(GiveUp(h)) /\ WF_vars(Follows(h)) /\ WF_vars(Apply(h)) /\ WF_vars(Say(h))

-----------------------------------------------------------------------------
(* Receiver q would take a packet of run r. Two VMs of one host are not     *)
(* asked about: the contract lets them reach each other.                    *)
Takes(q, r) == q # At[r] /\ st[q] # "dead" /\ port[r] = "open" /\ At[r] \in nb[q]
Over(r) == cell[r] = "ended"

\* The strict reading: once it is answered, no receiver that follows takes anything.
CutOff == \A r \in Runs : Over(r) => \A q \in Hosts : fol[q] \in {"yes", "was"} => ~Takes(q, r)
\* The letter of FenceResponse: only one that has not heard of it does. With the numbers of
\* versions as facts, that is: who applied the drop does not take a packet.
OnlyUnheard == \A r \in Runs : Over(r) => \A q \in Hosts : Takes(q, r) => At[r] \notin ap[q] /\ (gate = "open" => At[r] \notin db.in)
\* A host that takes part has no port open that should be closed.
NoOldPortBack == gate = "open" => \A r \in Runs : Over(r) /\ At[r] \in db.in => port[r] # "open"
\* Nobody drops a host but for a run that it did not close.
DropHasReason == \A h \in Senders : h \notin db.in => db.for[h] # {}

\* Every Fence ends, whatever is away.
FenceEnds == \A r \in Runs : (db.fen[r] = "asked") ~> (db.fen[r] # "asked")
\* A Withdraw may wait for its host, and for nothing else.
WithdrawEnds == \A r \in Runs : (db.fen[r] = "withdraw") ~> (db.fen[r] # "withdraw" \/ st[At[r]] \in {"silent", "dead"})
\* A host that works in the end takes part in the end, and follows.
Works(h) == <>[](st[h] = "ok")
HostComesBack == \A h \in Senders : Works(h) => <>[](h \in db.in)
FollowsAgain == \A h \in Hosts : Works(h) => <>[](fol[h] = "yes")
\* A receiver that works drops the old run in the end, however the Fence was answered.
SilentAtLast == \A r \in Runs, q \in Hosts : (Over(r) /\ Works(q)) => <>[](~Takes(q, r))
\* The state is served again after a restore.
ServesAgain == (gate # "open") ~> (gate = "open")
=============================================================================
