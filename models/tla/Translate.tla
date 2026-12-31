----------------------------- MODULE Translate -----------------------------
(***************************************************************************)
(* One piece of a public address: some of its ports for NAT, or all of it  *)
(* for a VM's own address or a load balancer. The VMs' hosts translate.    *)
(* The forwarders in front keep nothing that counts: they send a packet in *)
(* to a host, and let a host's packet out, each by its own table. One of   *)
(* them may be behind for ever. When may somebody else get the piece?      *)
(* Design 2026-12-31, "NAT, public addresses and public load balancers".   *)
(*                                                                         *)
(* One piece is enough: no rule for one looks at another. Its size does    *)
(* not matter, as long as pieces never overlap.                            *)
(*                                                                         *)
(* A user is a network interface, or a load balancer. There are no VPCs    *)
(* here: what must not reach another VPC must not reach another VM either. *)
(*                                                                         *)
(*   db    what the provider has on record.                                *)
(*         at: the hosts that have it now. who: its user, if the provider  *)
(*         chooses that. may: the hosts that had it, and did not say yet   *)
(*         that it is closed. wait: "others": the time in which the        *)
(*         outside forgets is not over, and only its last user may have    *)
(*         it. "all": it rests after a restore. Nobody opens it, but who   *)
(*         has it goes on                                                  *)
(*   seen  whether a host did what the record says, since the restore      *)
(*   has   what each host has: Nothing; New, to give to any interface; or  *)
(*         a user v, translated (on) or not any more. Lost: the host       *)
(*         started again, and has none of what it was given before         *)
(*   tbl   for each forwarder: the hosts that it knows for the piece. It   *)
(*         hears of a change at any time, or never                         *)
(*   mem   the users whose connections the outside remembers               *)
(*   st    "ok"; "cut": no word from or to the provider, and it goes on;   *)
(*         "gone": the operator deleted it, and said so that it is off     *)
(* Kind: "piece": it goes to one host, which gives it to one interface     *)
(*       after the other. "whole": the provider names the user, who may be *)
(*       on several hosts.                                                 *)
(* Check: a forwarder lets out only what its table says.                   *)
(* Behind: the forwarders that may miss a change. The others hear of it    *)
(*         before a wait is over.                                          *)
(* Silent: the hosts that may stay without contact, and go on, while a     *)
(*         rest after a restore ends. Any other is heard of before, or is  *)
(*         off. Without a restore any host may be silent for ever.         *)
(* No time: a wait may be over once the outside remembers nothing, but for *)
(*         what a silent host keeps alive that nobody waits for.           *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets
CONSTANTS Hosts, Users, Forwarders, Behind, Kind, Check, Silent, Restores, Mutation
Mutations == {"none", "forwardersWord", "saysFirst", "noHold", "byTime", "shared", "goesOnAfterStart", "deletesRunning", "deletedIsClean",
              "restsNot", "restsAtOnce", "keepsAll", "closesAll", "skipsRestore", "listsAll"}
ASSUME /\ Kind \in {"piece", "whole"} /\ Check \in BOOLEAN /\ Restores \in BOOLEAN
       /\ Silent \subseteq Hosts /\ Behind \subseteq Forwarders /\ Mutation \in Mutations
VARIABLES db, seen, has, tbl, mem, st
vars == <<db, seen, has, tbl, mem, st>>
Mut(m) == Mutation = m
None == "none"
Is(v, on) == [v |-> v, on |-> on]
Nothing == Is(None, FALSE)
New == Is("new", FALSE)
Lost == Is("lost", FALSE)
Piece == Kind = "piece"
Holds(h) == has[h] \notin {Nothing, Lost}           \* it translates, or could begin to
Passes(h, e) == has[h].on /\ (Check => h \in tbl[e])
\* What a forwarder is told. After a restore the record can name a host that has it for somebody else, so the host comes in only
\* once it did what the record says.
List == {h \in db.at : seen[h] \/ Mut("listsAll")}
Alive(u, hs) == \E h \in hs, e \in Forwarders : has[h].v = u /\ Passes(h, e)     \* one of hs still sends for it

Init ==
    /\ db = [who |-> None, at |-> {}, may |-> {}, wait |-> "no"] /\ seen = [h \in Hosts |-> TRUE]
    /\ has = [h \in Hosts |-> Nothing] /\ tbl = [e \in Forwarders |-> {}] /\ mem = {} /\ st = [h \in Hosts |-> "ok"]

-----------------------------------------------------------------------------
(* The provider.                                                            *)

Longer(w) == IF w = "all" THEN w ELSE "others"
\* An own address goes with its user at once, also away from a host that is lost: whatever comes for it is for that user.
Give(v, hs) ==
    /\ hs # db.at /\ hs # {}
    /\ IF Piece THEN v = None /\ Cardinality(hs) = 1 ELSE v # None
    /\ (db.at = {} /\ db.wait = "no") \/ (v # None /\ v = db.who)
    /\ db' = [db EXCEPT !.who = v, !.at = hs, !.may = @ \cup hs] /\ UNCHANGED <<seen, has, tbl, mem, st>>
\* A host gives it back, the user or the operator does not want it any more, or the VM is gone.
Take == db.at # {} /\ db' = [db EXCEPT !.at = {}, !.wait = Longer(@)] /\ UNCHANGED <<seen, has, tbl, mem, st>>

Closed ==
    IF Mut("forwardersWord") THEN \A e \in Forwarders : tbl[e] = {}
    ELSE db.may = {} \/ (Mut("byTime") /\ \A h \in db.may : st[h] # "ok")
\* The waiting time is over. It begins when the last host said that it is closed. After a restore these are all hosts with contact,
\* whatever the record says of them: a backup does not know who got something since. One that is heard of again before the end
\* has to do what the record says as well, and then the time begins anew.
Away == {h \in Hosts : ~seen[h] /\ st[h] # "ok"}
Over ==
    /\ IF db.wait = "all" THEN Mut("restsAtOnce") \/ \A h \in Hosts : seen[h] \/ (h \in Away /\ (h \in Silent \/ ~Holds(h)))
       ELSE db.wait = "others" /\ db.at = {} /\ Closed
    /\ Mut("noHold") \/ \A u \in mem : Alive(u, Away)
    /\ \A e \in Forwarders \ Behind : tbl[e] = List
    /\ db' = [db EXCEPT !.wait = IF @ = "all" THEN "others" ELSE "no"] /\ UNCHANGED <<seen, has, tbl, mem, st>>

\* The backup is the truth. It may be of any time, so it may say anything. If there was a restore before, a host that is still
\* silent since then is off: somebody else may have got what it has, and a backup from before that would give it back.
Restore ==
    /\ Restores /\ (db.wait = "all" \/ (\A h \in Hosts : seen[h] \/ ~Holds(h)) \/ Mut("skipsRestore"))
    /\ seen' = [h \in Hosts |-> FALSE]
    /\ \E v \in IF Piece THEN {None} ELSE Users, may \in SUBSET {h \in Hosts : st[h] # "gone"} : \E at \in SUBSET may :
        /\ Piece => Cardinality(may) <= 1
        /\ db' = [who |-> v, at |-> at, may |-> may, wait |-> IF Mut("restsNot") THEN "others" ELSE "all"]
    /\ UNCHANGED <<has, tbl, mem, st>>

\* The operator deletes a host, and says with that: it is off, or was started again. That has to be true, as nobody can check it.
Delete(h) ==
    /\ st[h] = "cut" /\ (~Holds(h) \/ Mut("deletesRunning")) /\ st' = [st EXCEPT ![h] = "gone"]
    /\ db' = [db EXCEPT !.at = @ \ {h}, !.may = @ \ {h}, !.wait = IF Mut("deletedIsClean") THEN @ ELSE Longer(@)]
    /\ UNCHANGED <<seen, has, tbl, mem>>

-----------------------------------------------------------------------------
(* The hosts, the forwarders and the outside.                               *)

\* With contact, a host does what the record says, also after a restore: what it has and what it is given goes on, the rest it
\* closes, with its connections. What it was given before it started again is not its own any more.
Hear(h) ==
    /\ st[h] = "ok" /\ (has[h] # Lost \/ Mut("goesOnAfterStart"))
    /\ LET its == Holds(h) /\ (Piece \/ has[h].v = db.who) /\ ~(Mut("closesAll") /\ ~seen[h])
           now == IF Mut("keepsAll") /\ ~seen[h] THEN has[h]
                  ELSE IF h \notin db.at THEN Nothing
                  ELSE IF its THEN has[h]
                  ELSE IF db.wait = "all" THEN Nothing
                  ELSE IF Piece THEN New ELSE Is(db.who, TRUE) IN
        (has[h] # now \/ ~seen[h]) /\ has' = [has EXCEPT ![h] = now] /\ seen' = [seen EXCEPT ![h] = TRUE]
    /\ UNCHANGED <<db, tbl, mem, st>>
Say(h) ==
    /\ st[h] = "ok" /\ seen[h] /\ h \in db.may \ db.at /\ (~Holds(h) \/ Mut("saysFirst"))
    /\ db' = [db EXCEPT !.may = @ \ {h}] /\ UNCHANGED <<seen, has, tbl, mem, st>>
\* It started again: what it had goes back, and waits like everything that comes back.
SayLost(h) ==
    /\ st[h] = "ok" /\ has[h] = Lost /\ has' = [has EXCEPT ![h] = Nothing] /\ seen' = [seen EXCEPT ![h] = TRUE]
    /\ db' = [db EXCEPT !.at = @ \ {h}, !.may = @ \ {h}, !.wait = IF h \in db.may THEN Longer(@) ELSE @]
    /\ UNCHANGED <<tbl, mem, st>>

\* The host gives it to an interface, whether the provider is there or not. The one that had it last gets it at once, all others
\* only after a wait. With "shared", the port of a connection that ended is free for every VM of the host.
Use(h, u) ==
    /\ Piece /\ Holds(h) /\ ~has[h].on /\ (has[h] = New \/ has[h].v = u \/ Mut("shared"))
    /\ has' = [has EXCEPT ![h] = Is(u, TRUE)] /\ UNCHANGED <<db, seen, tbl, mem, st>>
Leave(h) == Piece /\ has[h].on /\ has' = [has EXCEPT ![h].on = FALSE] /\ UNCHANGED <<db, seen, tbl, mem, st>>
OverHere(h) ==
    /\ Piece /\ Holds(h) /\ ~has[h].on /\ has[h].v \in Users \ mem
    /\ has' = [has EXCEPT ![h] = New] /\ UNCHANGED <<db, seen, tbl, mem, st>>

Cut(h) == st[h] = "ok" /\ st' = [st EXCEPT ![h] = "cut"] /\ UNCHANGED <<db, seen, has, tbl, mem>>
\* Without power. It counts as cut until it is heard of again.
Off(h) ==
    /\ st[h] # "gone" /\ st' = [st EXCEPT ![h] = "cut"]
    /\ has' = [has EXCEPT ![h] = IF Piece THEN Lost ELSE Nothing] /\ <<st', has'>> # <<st, has>> /\ UNCHANGED <<db, seen, tbl, mem>>
\* Also one that was deleted: it is there as a new one.
Back(h) == st[h] # "ok" /\ st' = [st EXCEPT ![h] = "ok"] /\ UNCHANGED <<db, seen, has, tbl, mem>>

ForwarderHears(e) == tbl[e] # List /\ tbl' = [tbl EXCEPT ![e] = List] /\ UNCHANGED <<db, seen, has, mem, st>>
\* A connection comes to be: the VM's packet gets out by a forwarder. For a load balancer the client's packet came in before, and
\* then the same table served.
Connect(h, e) == Passes(h, e) /\ has[h].v \notin mem /\ mem' = mem \cup {has[h].v} /\ UNCHANGED <<db, seen, has, tbl, st>>
\* Only once nothing gets out for that user any more.
Forget(u) ==
    /\ u \in mem /\ ~Alive(u, Hosts) /\ mem' = mem \ {u} /\ UNCHANGED <<db, seen, has, tbl, st>>

Next ==
    \/ \E v \in Users \cup {None}, hs \in SUBSET Hosts : Give(v, hs)
    \/ Take \/ Over \/ Restore
    \/ \E h \in Hosts : \/ Delete(h) \/ Hear(h) \/ Say(h) \/ SayLost(h) \/ Leave(h) \/ OverHere(h) \/ Cut(h) \/ Off(h) \/ Back(h)
                        \/ \E u \in Users : Use(h, u)
                        \/ \E e \in Forwarders : Connect(h, e)
    \/ \E e \in Forwarders : ForwarderHears(e)
    \/ \E u \in Users : Forget(u)
Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* The provider knows of each host that has it, but for those that still have to answer after a restore.
SaysTrue == \A h \in Hosts : Holds(h) /\ seen[h] => h \in db.may
\* Never two users, and a piece never on two hosts.
OneUser == \A g, h \in Hosts : g # h /\ Holds(g) /\ Holds(h) => ~Piece /\ has[g] = has[h]
\* An answer, or the next packet of a client, comes in by a forwarder with any table: to nobody, or to whom it is for.
NoForeignData == \A u \in mem, e \in Forwarders : \A h \in tbl[e] : has[h].on => has[h].v = u
\* A host with power closes only what the record does not give it, also after a restore.
Quiet == [][\A h \in Hosts : has[h].on /\ has'[h] = Nothing => st'[h] = "cut" \/ h \notin db.at \/ (~Piece /\ has[h].v # db.who)]_vars

\* Somebody else gets it in the end, although no forwarder ever hears anything, if each silent host comes back or is deleted, and
\* the restores end.
Handed == <>[][~Restore]_vars => (db.at = {} ~> db.at # {})
\* A host may come and go for ever: when it is heard of, it also gets to say what it has.
Fair ==
    /\ \A h \in Hosts : SF_vars(Hear(h) \/ Say(h) \/ SayLost(h)) /\ SF_vars((h \in db.may \/ ~seen[h]) /\ (Back(h) \/ Delete(h)))
    /\ \A u \in Users : WF_vars(Forget(u))
    /\ WF_vars(Over) /\ SF_vars(\E v \in Users \cup {None}, hs \in SUBSET Hosts : Give(v, hs))
LiveSpec == Spec /\ Fair
=============================================================================
