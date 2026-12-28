------------------------------- MODULE CutOff -------------------------------
(***************************************************************************)
(* How a run of a VM is cut off from the network, when each host has an    *)
(* OVN of its own and follows the provider's state at its own pace.        *)
(* Design 2026-12-28, section 6.                                           *)
(*                                                                         *)
(* The fact that all of this is about: a receiving host believes whatever  *)
(* host a packet comes from, as long as that host is in its list. It       *)
(* cannot tell which VM on that host sent it. So an old run is silent only *)
(* if its own host closed the port (step 1), or if the receiver has taken  *)
(* the whole host out of its list (step 2).                                *)
(*                                                                         *)
(* A Fence is answered once the old host confirmed step 1, or once step 2  *)
(* is recorded. Nobody waits until the other hosts applied it: until then  *)
(* they may take packets of the old run. NoGap says that there is no such  *)
(* time, and breaks (CutOffGap.cfg).                                       *)
(*                                                                         *)
(*   db      the provider's etcd: who takes part, where a run may be on    *)
(*           the network, the Fences, and what the hosts have confirmed    *)
(*   pend    a host is taken back in: decided, the write not yet landed.   *)
(*           It may be one of a deposed leader                             *)
(*   gate    after etcd came back from a backup: closed until the cells    *)
(*           were asked                                                    *)
(*   cell    what the cells know of each run. It is not in that etcd       *)
(*   port, nb, ap, st   on the hosts: a run's port, the hosts that Open    *)
(*           vSwitch takes packets from, whose drop that includes, health  *)
(*                                                                         *)
(* A restart of the provider, or another leader, is no step here. Each of  *)
(* its steps starts from db alone, so it may restart before any of them.   *)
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
          Nic,          \* and its network interface, which may pass from one VM to another
          Movers,       \* runs that come as the target of a live move
          Faults,       \* of "silent", "stuck", "dead"
          Leavers,      \* hosts whose object may be deleted, and come back
          Restores,     \* how often the provider's etcd comes back from a backup
          Mutation
Mutations == {"none", "byTime", "waitsForAll", "saysFirst", "ovnsWord", "backWithOpenPort", "backBehind",
              "backOnOldFacts", "leansSilently", "forgetsSource", "openAtAttach", "staleList",
              "forgetsClosed", "servesAtOnce", "answersUnasked", "numbersGoOn", "handsOverEarly",
              "joinsAtOnce", "joinsWithOpenPort", "saysItRuns", "servesBoth", "goesByEpochs"}
ASSUME /\ Mutation \in Mutations /\ Movers \subseteq Runs /\ Faults \subseteq {"silent", "stuck", "dead"}

VARIABLES db, pend, gate, cell, bk, port, nb, ap, st, left
prov == <<db, pend, gate>>
host == <<port, nb, ap, st>>
vars == <<db, pend, gate, cell, bk, port, nb, ap, st, left>>

Mut(m) == Mutation = m
Senders == {At[r] : r \in Runs}          \* only these can ever be dropped
Out(d) == Senders \ d.in
None == "none"
On(h) == {r \in Runs : At[r] = h}
Before(r) == {q \in Runs : VM[q] = VM[r] /\ Ep[q] < Ep[r]}
Others(r) == {q \in Runs : Nic[q] = Nic[r] /\ VM[q] # VM[r]}   \* their epochs say nothing about r's

\* db: in: who takes part; for: the runs that a host is dropped for; pl: the place of a run;
\* fen: its Fence; clo: the runs whose host said "closed"; wd: the drops that a host said it has
\* gone: the hosts without an object. Nobody has them in the list, so they are not in "in" either
Init ==
    /\ db = [in |-> Senders, for |-> [h \in Senders |-> {}], pl |-> [r \in Runs |-> None],
             fen |-> [r \in Runs |-> "no"], clo |-> {}, wd |-> [h \in Hosts |-> {}], gone |-> {}]
    /\ pend = [h |-> None, ok |-> FALSE] /\ gate = "open"
    /\ cell = [r \in Runs |-> None] /\ bk = <<>>
    /\ port = [r \in Runs |-> None] /\ nb = [h \in Hosts |-> Senders] /\ ap = [h \in Hosts |-> {}]
    /\ st = [h \in Hosts |-> "ok"] /\ left = Restores

-----------------------------------------------------------------------------
(* Core's calls, by way of a cell.                                          *)

\* On the host. The port is made, and stays closed.
Attach(r) ==
    /\ port[r] = None /\ st[At[r]] = "ok" /\ cell[r] \notin {"ended", "unused"}
    /\ port' = [port EXCEPT ![r] = IF Mut("openAtAttach") THEN "open" ELSE "tap"]
    /\ UNCHANGED <<prov, cell, bk, nb, ap, st, left>>

Serves == gate = "open"
\* A run is out of the way for whoever gets its interface next: its port was never open, or is
\* closed, or a drop is recorded for it. The same facts that answer a Fence.
CutByDrop(d, r) ==
    /\ At[r] \notin d.in /\ (r \in d.for[At[r]] \/ At[r] \in d.gone \/ Mut("leansSilently"))
    /\ Mut("waitsForAll") => \A q \in Hosts \ {At[r]} : At[r] \in d.wd[q]
Away(d, r) == d.pl[r] = None \/ d.fen[r] = "ok" \/ (d.pl[r] = "shut" /\ (r \in d.clo \/ CutByDrop(d, r)))
Refused(r) == db.fen[r] # "no" \/ db.pl[r] = "shut"
\* Only once every earlier run is over, or beside it as the target of a move.
\* A host that is dropped takes no new one.
Commit(r) ==
    /\ Serves /\ port[r] # None /\ db.pl[r] = None /\ ~Refused(r) /\ At[r] \in db.in
    /\ \A q \in Others(r) : Away(db, q) \/ Mut("handsOverEarly")
    /\ \/ r \notin Movers /\ (\A q \in Before(r) : db.fen[q] = "ok") /\ cell' = [cell EXCEPT ![r] = "on"]
       \/ r \in Movers /\ (\E q \in Before(r) : db.pl[q] = "on") /\ cell' = [cell EXCEPT ![r] = "target"]
    /\ db' = [db EXCEPT !.pl[r] = cell'[r]]
    /\ UNCHANGED <<pend, gate, bk, host, left>>

\* The cell writes down that the target is to be the active one, before it asks for that. The cell
\* of the source may hear of it only later: until then it says that the source runs.
Switch(r) ==
    /\ cell[r] = "target" /\ cell' = [cell EXCEPT ![r] = "switching"]
    /\ UNCHANGED <<prov, bk, host, left>>
\* The target becomes the place, in one write with the end of the source. The source
\* is not yet known to be closed, and that stays on record.
Promote(r) ==
    /\ Serves /\ db.pl[r] = "target" /\ cell[r] = "switching"
    /\ LET old == {q \in Before(r) : db.pl[q] = "on"} IN
       db' = [db EXCEPT !.pl = [q \in Runs |-> IF q = r THEN "on" ELSE IF q \in old THEN "shut" ELSE @[q]]]
    /\ UNCHANGED <<pend, gate, cell, bk, host, left>>
\* The answer to that, which may never arrive.
Promoted(r) ==
    /\ cell[r] = "switching" /\ db.pl[r] = "on"
    /\ cell' = [q \in Runs |-> IF q = r THEN "on" ELSE IF q \in Before(r) /\ cell[q] = "on" THEN "left" ELSE cell[q]]
    /\ UNCHANGED <<prov, bk, host, left>>

\* A Fence, or a Withdraw, of one run. What was never on the network is over at once: its
\* port was never open, and its Commit is refused from now on. After a restore the record may
\* lack a Commit, so nothing is answered from it before the cells were asked.
End(r, how) ==
    /\ gate # "closed" \/ Mut("answersUnasked")
    /\ \/ db.fen[r] = "no" \/ (how = "asked" /\ db.fen[r] = "withdraw")
    /\ how = "asked" \/ cell[r] # None      \* only a Fence is for what nobody committed
    /\ LET never == db.pl[r] \in {None, "target"} \/ (Mut("forgetsSource") /\ cell[r] = "left") IN
       /\ db' = [db EXCEPT !.pl[r] = "shut", !.fen[r] = IF never THEN "ok" ELSE how]
       /\ cell' = [cell EXCEPT ![r] = IF never THEN IF @ \in {None, "target"} THEN "unused" ELSE "ended"
                                       ELSE IF Mut("saysItRuns") \/ Mut("servesBoth") THEN @ ELSE "ending"]
    /\ UNCHANGED <<pend, gate, bk, host, left>>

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
    /\ ap' = IF Mut("numbersGoOn") /\ left < Restores THEN ap ELSE [h \in Hosts |-> ap[h] \ {x}]
    /\ UNCHANGED <<gate, cell, bk, port, nb, st, left>>

\* The host is dropped already, for another run. The Fence relies on that, and says so in
\* the record of the host: a write that a decision to take it back in does not survive.
Lean(r) ==
    /\ r \in ToCut(db) /\ At[r] \notin db.in \cup db.gone /\ r \notin db.for[At[r]]
    /\ db' = [db EXCEPT !.for[At[r]] = @ \cup {r}] /\ Touched(At[r])
    /\ UNCHANGED <<gate, cell, bk, host, left>>

\* The answer to the Fence. A Withdraw is answered by the same facts, but drops nobody.
Answer(r) ==
    /\ Serves /\ db.fen[r] \in {"asked", "withdraw"}
    /\ r \in db.clo \/ CutByDrop(db, r) \/ Mut("byTime")
    /\ db' = [db EXCEPT !.fen[r] = "ok"] /\ cell' = [cell EXCEPT ![r] = "ended"]
    /\ UNCHANGED <<pend, gate, bk, host, left>>

\* A dropped host is taken back in: it closed all that it was dropped for, and is up to
\* date. Two records (the host's word, and its entry) make two steps.
Decide(h) ==
    /\ h \notin db.in \cup db.gone /\ pend.h = None /\ gate = "open"
    /\ db.for[h] \subseteq db.clo \cup {"new"} \/ Mut("backWithOpenPort")
    /\ "new" \in db.for[h] => h \in db.wd[h]
    /\ Out(db) \ {h} \subseteq db.wd[h] \/ Mut("backBehind")
    /\ pend' = [h |-> h, ok |-> TRUE]
    /\ UNCHANGED <<db, gate, cell, bk, host, left>>
Land ==
    /\ pend.h # None /\ pend' = [h |-> None, ok |-> FALSE]
    /\ db' = IF pend.ok \/ (Mut("backOnOldFacts") /\ pend.h \notin db.in)
             THEN [db EXCEPT !.in = @ \cup {pend.h}, !.for[pend.h] = {}] ELSE db
    /\ UNCHANGED <<gate, cell, bk, host, left>>

\* The object of a host is deleted, once each run there is over and closed or cut off. The runs
\* that were only cut off go from the record: nobody knows them any more.
Leave(h) ==
    /\ h \in Leavers \ db.gone /\ gate = "open" /\ \A r \in On(h) : cell[r] \in {None, "ended", "unused"}
    /\ db' = [db EXCEPT !.in = @ \ {h}, !.for[h] = {}, !.gone = @ \cup {h}, !.pl = [r \in Runs |-> IF At[r] = h /\ @[r] = "shut" THEN "forgotten" ELSE @[r]],
                       !.wd = [q \in Hosts |-> @[q] \ {h}]]
    /\ Touched(h) /\ ap' = [q \in Hosts |-> ap[q] \ {h}]
    /\ UNCHANGED <<gate, cell, bk, port, nb, st, left>>
\* It comes back, or never went away. It begins as a host that is dropped, for "new": it gets in
\* once it applied a version from after that, and with it closed what that version does not name.
Join(h) ==
    /\ h \in db.gone /\ gate = "open"
    /\ db' = [db EXCEPT !.gone = @ \ {h}, !.in = IF Mut("joinsAtOnce") THEN @ \cup {h} ELSE @,
                       !.for[h] = IF Mut("joinsAtOnce") THEN {} ELSE {"new"}, !.wd[h] = @ \ {h}]
    /\ ap' = [ap EXCEPT ![h] = @ \ {h}]
    /\ UNCHANGED <<pend, gate, cell, bk, port, nb, st, left>>

-----------------------------------------------------------------------------
(* The provider's etcd comes back from a backup.                            *)

\* The mutation staleList also needs an old state: a replica that is behind.
Backup ==
    /\ Restores > 0 \/ Mut("staleList")
    /\ bk = <<>> /\ bk' = <<db>> /\ UNCHANGED <<prov, cell, host, left>>
\* Versions are counted anew under a name of their own, so no word from before counts:
\* not one in the backup, and not one that a host still sends.
Restore ==
    /\ left > 0 /\ bk # <<>> /\ left' = left - 1
    /\ db' = [bk[1] EXCEPT !.wd = [h \in Hosts |-> {}]]
    /\ ap' = [h \in Hosts |-> IF Mut("numbersGoOn") THEN Senders \ {h} ELSE {}]
    /\ gate' = IF Mut("servesAtOnce") THEN "open" ELSE "closed"
    /\ pend' = [h |-> None, ok |-> FALSE]
    /\ UNCHANGED <<cell, bk, port, nb, st>>
\* The cells say which runs there are and which are over. Each that is over is cut off once more.
\* One whose end a cell asked for counts as over, also if the cell has no answer yet ("ending", which
\* it writes down before it asks): its network interface may have passed on to another VM since.
\* A target that was never to be the active one ("unused") says nothing of the runs before it: they
\* go on. It is closed or cut off once more like the others, by itself. That an earlier run counts as
\* active does not show that its port was never open: the cell of that one may be behind.
Off(r) == \/ cell[r] \in {"left", "ending", "ended", "unused"}
          \/ cell[r] = "on" /\ \E q \in Runs : r \in Before(q) /\ cell[q] \in {"switching", "on", "ending", "ended"}
NoPort(r) == Mut("goesByEpochs") /\ \E q \in Before(r) : cell[q] = "on"
\* If the cells are wrong, two VMs have one interface. Nobody chooses: both are cut off, and the
\* next run of either can have it. All others are served meanwhile.
Has(r) == cell[r] \in {"on", "switching"} /\ ~Off(r)
Contested(r) == Has(r) /\ (\E q \in Others(r) : Has(q)) /\ ~Mut("servesBoth")
AskCells ==
    /\ gate = "closed" /\ gate' = "asked"
    /\ db' = [db EXCEPT
         !.pl = [r \in Runs |-> IF Off(r) \/ Contested(r) \/ @[r] = "shut" THEN "shut" ELSE IF cell[r] = "switching" THEN "on" ELSE cell[r]],
         !.fen = [r \in Runs |-> IF cell[r] \in {"ending", "ended", "unused"} \/ Contested(r) THEN IF @[r] = "ok" \/ NoPort(r) THEN "ok" ELSE "again" ELSE @[r]]]
    /\ UNCHANGED <<pend, cell, bk, host, left>>
\* Until then no host gets anything but the order to close a port. Receivers go by what
\* they have, and that has the old drops.
OpenGate ==
    /\ gate = "asked" /\ gate' = "open"
    /\ \A r \in Runs : db.fen[r] = "again" => r \in db.clo \/ (At[r] \notin db.in /\ r \in db.for[At[r]])
    /\ db' = [db EXCEPT !.fen = [r \in Runs |-> IF @[r] = "again" THEN "ok" ELSE @[r]]]
    /\ cell' = [r \in Runs |-> IF db.fen[r] = "again" THEN "ended" ELSE cell[r]]
    /\ UNCHANGED <<pend, bk, host, left>>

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
    /\ UNCHANGED <<pend, gate, cell, bk, nb, ap, st, left>>
CloseLate(r) ==
    /\ Mut("saysFirst") /\ st[At[r]] = "ok" /\ r \in db.clo /\ port[r] \in {"tap", "open"}
    /\ port' = [port EXCEPT ![r] = "closed"] /\ UNCHANGED <<prov, cell, bk, nb, ap, st, left>>

\* The list of hosts takes effect in the kernel, with the flows that it remembers.
Apply(h) ==
    /\ st[h] = "ok" /\ gate = "open"
    /\ \/ nb' = [nb EXCEPT ![h] = db.in] /\ ap' = [ap EXCEPT ![h] = Out(db)]
       \/ Mut("staleList") /\ bk # <<>> /\ nb' = [nb EXCEPT ![h] = bk[1].in] /\ ap' = [ap EXCEPT ![h] = {}]
    \* What the state does not name is closed with it. Only a host whose object was gone needs that:
    \* any other has the order to close.
    /\ port' = [r \in Runs |-> IF At[r] = h /\ port[r] = "open" /\ db.pl[r] # "on" /\ h \in Leavers /\ ~Mut("joinsWithOpenPort")
                               THEN "closed" ELSE port[r]]
    /\ <<nb', ap', port'>> # <<nb, ap, port>>
    /\ UNCHANGED <<prov, cell, bk, st, left>>
\* The host says what it has applied: with its next sign of life, so any time later.
Say(h) ==
    /\ st[h] = "ok" /\ gate = "open"
    /\ LET w == IF Mut("ovnsWord") THEN Out(db) ELSE ap[h] IN
       ~(w \subseteq db.wd[h]) /\ db' = [db EXCEPT !.wd[h] = @ \cup w]
    /\ UNCHANGED <<pend, gate, cell, bk, host, left>>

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
Next ==
    \/ \E r \in Runs : Attach(r) \/ Commit(r) \/ Switch(r) \/ Promote(r) \/ Promoted(r) \/ End(r, "asked") \/ End(r, "withdraw")
    \/ \E x \in Senders : Drop(x) \/ Decide(x) \/ Leave(x) \/ Join(x)
    \/ \E r \in Runs : Lean(r) \/ Answer(r)
    \/ Land \/ AskCells \/ OpenGate \/ Backup \/ Restore
    \/ \E r \in Runs : Open(r) \/ Close(r) \/ CloseLate(r)
    \/ \E h \in Hosts : Apply(h) \/ Say(h) \/ Fail(h) \/ Back(h)
Spec == Init /\ [][Next]_vars
\* No host has to come back, and no call of core has to come.
FairSpec ==
    /\ Spec /\ WF_vars(Land) /\ WF_vars(AskCells) /\ WF_vars(OpenGate)
    /\ \A x \in Senders : WF_vars(Drop(x)) /\ SF_vars(Decide(x))
    /\ \A r \in Runs : WF_vars(Lean(r)) /\ WF_vars(Answer(r)) /\ WF_vars(Close(r)) /\ WF_vars(Open(r))
    /\ \A h \in Hosts : WF_vars(Apply(h)) /\ WF_vars(Say(h))

-----------------------------------------------------------------------------
(* Receiver q would take a packet of run r. Two VMs of one host are not     *)
(* asked about: the contract lets them reach each other.                    *)
Takes(q, r) == q # At[r] /\ st[q] # "dead" /\ port[r] = "open" /\ At[r] \in nb[q]
Over(r) == cell[r] \in {"ended", "unused"}

\* A Fence is answered only when it is in effect at the backend: the port is closed, or the
\* state that everybody follows no longer has the host.
AnswerHolds == [][\A r \in Runs : ~Over(r) /\ Over(r)' => port'[r] # "open" \/ At[r] \notin db'.in]_vars
\* After it, only a receiver that has not heard of the drop takes a packet, and none if the
\* run's own host confirmed. While a restored state is not served, it says nothing.
OnlyUnheard == \A r \in Runs : Over(r) => \A q \in Hosts : Takes(q, r) =>
    At[r] \notin ap[q] /\ r \notin db.clo /\ (gate = "open" => At[r] \notin db.in)
\* A receiver that does not take packets of a run that is over never does so again.
StaysSilent == [][\A r \in Runs, q \in Hosts : Over(r) /\ ~Takes(q, r) => ~Takes(q, r)']_vars
\* A host that takes part has no port open that should be closed.
NoOldPortBack == gate = "open" => \A r \in Runs : Over(r) /\ At[r] \in db.in => port[r] # "open"
\* When it is decided to take a host back in, it is up to date itself.
BackUpToDate == [][pend.h = None /\ pend'.h # None => \A r \in Runs : Over(r) => ~Takes(pend'.h, r)]_vars
\* Nobody drops a host but for a run that it did not close, or while it is new.
DropHasReason == \A h \in Senders : h \notin db.in \cup db.gone => db.for[h] # {}
\* An interface that passes to another VM is on the network with one of them at a time. A port
\* that is still open on a dropped host does not count: that is the gap of a Fence.
OneMachine == gate = "open" => \A r \in Runs : \A q \in Others(r) :
    ~(port[r] = "open" /\ At[r] \in db.in /\ port[q] = "open" /\ At[q] \in db.in)

\* What does not hold: that a receiver which works takes nothing from the answer on.
NoGap == \A r \in Runs, q \in Hosts : Over(r) /\ st[q] = "ok" => ~Takes(q, r)

\* Every Fence ends, whatever is away.
FenceEnds == \A r \in Runs : (db.fen[r] = "asked") ~> (db.fen[r] # "asked")
\* A Withdraw may wait for its host, and for nothing else.
WithdrawEnds == \A r \in Runs : (db.fen[r] = "withdraw") ~> (db.fen[r] # "withdraw" \/ st[At[r]] \in {"silent", "dead"})
\* A host that works in the end takes part in the end.
Works(h) == <>[](st[h] = "ok")
HostComesBack == \A h \in Senders \ Leavers : Works(h) => <>[](h \in db.in)
\* So does one that is new, or was deleted and is back.
NewHostGetsIn == \A h \in Leavers : (Works(h) /\ <>[](h \notin db.gone)) => <>[](h \in db.in)
\* The gap ends: a receiver that works drops the old run.
SilentAtLast == \A r \in Runs, q \in Hosts : (Over(r) /\ Works(q)) => <>[](~Takes(q, r))
\* The state is served again after a restore.
ServesAgain == (gate # "open") ~> (gate = "open")
=============================================================================
