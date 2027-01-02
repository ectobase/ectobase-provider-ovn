# Protocol models (TLA+)

They answer two questions about the design of this provider, before there is code: when is a run of a VM cut off from the
network, and when may an address go to somebody else, inside a VPC or outside? Both are hard for the same reason. Each host has a complete OVN of its own and
follows the provider's state at its own pace, and **a receiver believes whatever host a packet comes from, as long as that host is in
its list**.

| Model | What it is about |
|---|---|
| `CutOff.tla` | one or two VMs, their runs, and the hosts: attach, commit, live move, withdraw, Fence; the old host closes the port (step 1), or the state for all others no longer has that host (step 2), and it is taken back in later; a network interface that passes to another VM; a host whose object is deleted, and that comes back; a restore of the provider's etcd. `MCCutOff.tla` has the runs that are checked |
| `AddressReuse.tla` | one address, or one tunnel number, with owners without an end: when it may be given out again |
| `Translate.tla` | a piece of a public address, or all of it, to which the VMs' hosts translate: when may another VM have it, with forwarders that never hear of a change, hosts that are silent or deleted, and a restore? |

## When a Fence is answered

**Once the run's own host confirmed that the port is closed, or once the drop of that host is recorded.** Nobody waits until the other hosts
applied the drop. That is what the contract asks for: in effect at the backend, and not at every host (`FenceResponse`).

**The gap.** If the old host did not confirm, but still runs, then the other hosts take packets of the old run until each applied the drop:
1 to 3 seconds with OVN, and more on a host with many VMs. `CutOffGap` shows it, and has to fail. The models show that this is all:

- There is no gap if the old host confirmed (`OnlyUnheard`), and it ends at each receiver that works (`SilentAtLast`).
- It does not come back (`StaysSilent`), also not after a restart, a restore, or when the host is taken in again.

**Why nobody waits for the others:** one host that fails at that moment would hold up the Fence. Without a limit for that, it would never be
answered (`waitsForAll`), and with one, every Fence of a lost rack would take that long.

## When a public address or its ports may go to somebody else

The VMs' hosts translate, and forwarders in front of them only pass packets on. **The hosts are who counts, not the forwarders.** Without a restore, a
forwarder may have a table as old as it likes, for ever, and nothing reaches a wrong VM (`TranslateNoRestore`). The model has one piece. It stands
for some ports of an address (`piece`), or for all of it (`whole`: a VM's own address, or a load balancer). For a piece, a VM of the same VPC is a
stranger like any other. For an own address it is not (below).

- **Another interface gets it once every host that had it said that it is closed, and a waiting time after that** (`byTime`, `noHold`,
  `wholeNoHold`). Nobody asks the forwarders. That would not even help (`forwardersWord`).
- **A piece is with one interface at a time, also on one host.** If VMs share it, an answer for one reaches another one (`shared`). Only the
  interface that had it last gets it back at once.
- **An own address goes with its interface at once**, also away from a host that is lost.
- **It goes to another interface of the same VPC without the waiting time**, once every host that had it said that it is closed, is cut off or is
  deleted (`TranslateVPC`). Not on a host that is cut off with it. Another VPC waits as before (`toOtherVPC`).
- **A host that started again has none of what it was given before.** That goes back, and waits (`goesOnAfterStart`).
- **To delete a host means: it is off, or was started again.** What it had waits then (`deletedIsClean`). If it still runs, and one forwarder did not hear
  of the deletion, it reaches others (`deletesRunning`). If all heard of it, they keep it out (`TranslateWrongDelete`). There it matters that they
  look at the sender (`deletesRunningNoCheck`). Without a restore it is a second guard (`TranslateNoCheck`).

Two things are accepted for that inside the VPC (2027-01-01), and both are real. Another VPC is not reached by either of them, without a restore
not even by a late answer (`TranslateVPCNoRestore`):

| Case | It breaks |
|---|---|
| what comes late for the VM before reaches the next one, also if its host had closed it | `TranslateVPCNext` |
| a host is cut off and still runs, and a forwarder has not heard of it: what is for the next VM reaches the one before | `TranslateVPCBefore` |

### After a restore

**The backup is the truth.** What it does not name is free at once, although somebody may have it. So here the forwarders do count:

- **Nothing is given out, and no host opens what it did not have, before each forwarder that the record knows has a table of the new life**
  (`restsNot`, `wholeRestsNot`, `opensAtOnce`). No host is asked. What a host has and the record gives it goes on (`closesAll`).
- **A host is out until it did what the record says** (`keepsAll`). Forwarders with the new table know only such hosts (`listsAll`) and let nothing
  out for others (`restoreNoCheck`). So one that is silent reaches nobody, and nobody waits for it.
- **Before a second restore, a host that is silent since the first one has to be off** (`skipsRestore`).

Three cases are accepted, and in the docs. The models show that they are real, and that nothing else breaks:

| Case | It breaks | All that breaks |
|---|---|---|
| a late answer for a VM that got its piece after the backup | `TranslateLate` | that is what `NoForeignData` leaves out in all of them |
| a forwarder does not come back, and the wait for it ends (30 s) | `TranslateTwoFaults` | `TranslateRunsOut`, `TranslateWholeRunsOut`, `TranslateVPCRunsOut`: only by the old table (`OnlyByOldTable`) |
| a forwarder that is newer than the backup: nobody knows to wait for it | `TranslateNewer` | `TranslateNewerOnly`: the same |

## Running

```
./check.sh quick      # with every change of what is modelled here (make models)
./check.sh            # everything (make models-all)
./check.sh mutations  # each drops one rule, and must break its property
./run.sh MCCutOff CutOffMove -difftrace   # one configuration
```

They need `tlc` 2.18, which the dev shell has: the package `tlaplus18` of nixpkgs. The package `tlaplus` there does not know the option `-noGenerateSpecTE`.
`check.sh` knows what each configuration has to give: `pass`, or the property that has to break.
`TLC_WORKERS`, `TLC_HEAP` (3g) and `TLC_OFFHEAP` (2g) set what it takes.

## What holds

| Property | In words |
|---|---|
| `AnswerHolds` | at the moment of the answer the port is closed, or the recorded state no longer has the host |
| `OnlyUnheard` | after it, only a receiver that has not applied the drop takes packets of that run, and none if the old host confirmed |
| `StaysSilent` | a receiver that takes nothing of a run that is over never does so again |
| `NoOldPortBack` | a host that takes part has no port open of a run that is over |
| `BackUpToDate` | when a host is taken back in, it is up to date itself |
| `DropHasReason` | a host is dropped only for a run that it did not close, or while it is new |
| `OneMachine` | a network interface that passes on is on the network with one VM at a time |
| `FenceEnds`, `WithdrawEnds` | every Fence is answered, whatever is away. A Withdraw waits for its own host at most |
| `HostComesBack`, `NewHostGetsIn` | a host that works takes part again, by itself, also one that is new |
| `SilentAtLast`, `ServesAgain` | the gap ends at each receiver that works; the state is served again after a restore |
| `NoOldRights` | a host that counts never has the old owner of an address when there is a new one, also not a VM that a restored state does not know |
| `FreeAgain`, `CountsAgain` | an address that was given back becomes free; a host that is back counts again, however much changes meanwhile |
| `SaysTrue` | the provider knows each host that has a public piece open, or that it has to hear from it after a restore |
| `OneUser` | of hosts that did what the record says, a piece is never on two; an address of one user is never open for another one too, but for one of the same VPC |
| `NoForeignData` | what comes from outside for an old connection reaches nobody, or whom it is for, by whatever forwarder. For an own address that is anybody of the same VPC. After a restore, but for a late answer for who got the piece after the backup |
| `NotTheNext`, `NotTheOneBefore` | inside a VPC an own address reaches only the VM that it is for. They do not hold |
| `NotEvenLate` | also not such an answer. It does not hold |
| `OnlyByOldTable` | if something reaches the wrong VM, then by a forwarder with a table from before the restore |
| `Quiet` | a host with power closes only what the record does not give it, also after a restore |
| `Handed` | a public piece gets a new user in the end, if each silent host that the record names comes back or is deleted |

## The rules that this needs

1. **A port opens only when the provider's state names this host for this run**, not at `Attach`. Else a run that nobody committed is on the
   network, and a Fence of it has no host to ask (`openAtAttach`).
2. **The source of a live move stays on record until it is closed.** `Promote` moves the place to the target. A Fence of the source must still
   know that its port may be open (`forgetsSource`).
3. **A Fence that relies on a drop which is there already has to say so in the host's record.** Else the host is taken back in for the first
   Fence while the second relies on the drop. Taking it back is a write on the version that was read, and needs each of these runs to be
   confirmed as closed (`leansSilently`, `backOnOldFacts`, `backWithOpenPort`).
4. **A host that is taken back in has the drops of the others first** (`backBehind`). It says so once the kernel has them, and not when OVN does
   (`ovnsWord`).
5. **After a restore of the provider's etcd each host is as one that was deleted and comes back** (rule 11), and nobody runs. The cells
   bring the runs back with the Commits that core repeats anyway, and the hosts get the state only after that, or after a limit. Nothing has to
   be asked, and it does not matter how old the backup is: no host takes part before it closed what the state does not name. A host that took part at once, as the
   backup says, would have ports open that nobody knows (`keepsHosts`). So a call can be answered at once, also for a run that the record lacks. A
   confirmation names the life of the etcd as well as the version, as versions are counted again (`numbersGoOn`).
6. **An agent starts from a fresh read.** From a replica that is behind, it would take a dropped host in again (`staleList`).
7. **An address is given out again once every host that counts confirmed that its old owner is gone** (`givesAtOnce`). This goes on in the
   background, with what the hosts say anyway. A host without contact is not waited for (`neverGivesUp`). Each address waits for its own version,
   and not for the newest: if all waited for that, none would be free while others are given back all the time.
8. **"Up to date" is a fixed version**, from after the moment when the host was heard of again. If it were the newest one, a host would never
   catch up while others change things (`chasesNewest`). A host that was not waited for
   gets a note, before the address is given out (`HostState.spec.catchUp`). It counts once it has that version. Without the note nobody
   would know that it is behind (`skipsSilently`).
9. **A network interface passes to another VM once each run of the VM before is closed or cut off**, by the facts that answer a Fence
   (`handsOverEarly`). The epochs of two VMs say nothing about each other, so the record of the interface decides: it has one holder. It keeps
   its number, its MAC and its addresses, so nobody has to be waited for: a host that still knows the old place sends to a closed port.
10. **After a restore a cell repeats a Commit only of a run whose end it did not ask for.** Its interface may have passed on by then. Core writes down
    that it wants an end before it asks (a `Fence`, or the deletion of the `NetworkAttachment`). The cell of the source of a live move may repeat its Commit
    until it heard of the switch. It is refused once the target is on record as the active one.
11. **A host that is new begins as dropped**, also one that was deleted and comes back (`joinsAtOnce`). It gets in once it applied the state, and
    with that closed each port that the state does not name: nobody else remembers those (`joinsWithOpenPort`).
12. **Who comes first after a restore has the interface.** Another VM that wants it waits until that one is closed or cut off, as always (rule 9).

## Results

TLC 2.18, 4 workers, on a laptop that did other work too. `Translate` is from a desktop PC, with 8 workers. "States" are distinct ones.
`TranslateLarge` and `TranslateWholeLarge` count hosts, users and forwarders that only change places once (`Alike`). Without that they have 15,629,116 and
86,774,778 states, and passed too, in 3 and 61 minutes. So do `TranslateVPC`, `TranslateVPCRunsOut` and `TranslateVPCLarge`. The first two have 5,000,302 and
11,220,855 states without it, and passed too. The quick ones of them ran on the laptop, and the full ones on the PC with 5 or 6 workers.

| Configuration | Set | What it has | Gives | States | Time |
|---|---|---|---|---|---|
| `CutOffTwoVMs` | quick | two VMs on one host, a receiver, a lost host | pass | 27,829 | 2 s |
| `CutOffMove` | quick | a live move, a lost host | pass | 49,489 | 2 s |
| `CutOffNextRun` | quick | the next run elsewhere, a lost host | pass | 18,331 | 2 s |
| `CutOffRestore` | quick | one run, a lost host, a restore | pass | 5,648 | 2 s |
| `CutOffHandOver` | quick | the network interface passes to another VM, a lost host | pass | 48,204 | 2 s |
| `CutOffLeave` | quick | a host is deleted with an open port and comes back, a lost host | pass | 213,493 | 6 s |
| `CutOffGap` | quick | that no receiver takes anything after the answer | **`NoGap` breaks** | 100 | 1 s |
| `CutOffLive` | quick | nothing waits for ever: two VMs, a silent host | pass | 18,048 | 10 s |
| `CutOffLiveFaults` | quick | the same: every fault | pass | 4,127 | 3 s |
| `CutOffLiveLeave` | quick | the same: a host is deleted and comes back | pass | 3,872 | 2 s |
| `AddressReuse`, `AddressReuseLive` | quick | 2 hosts, a restore | pass | 24,592 | 1 s, 16 s |
| `Translate` | quick | a piece of ports: hosts that are cut off, without power or deleted, restores | pass | 526,712 | 4 s |
| `TranslateWhole` | quick | the same for an own address or a load balancer | pass | 999,266 | 15 s |
| `TranslateNoRestore`, `TranslateWholeNoRestore` | quick | without a restore: not even a late answer, by a table of any age | pass | 9,456, 17,434 | 1 s |
| `TranslateNoCheck` | quick | the same, and the forwarders let out everything | pass | 10,800 | 1 s |
| `TranslateWrongDelete` | quick | a host is deleted that still runs, and all forwarders hear of it | pass | 25,248 | 1 s |
| `TranslateLate` | quick | a restore, and an answer that comes late | **`NotEvenLate` breaks** | 170,967 | 2 s |
| `TranslateTwoFaults` | quick | a host and a forwarder hear nothing of a restore, and the wait ends | **`NoForeignData` breaks** | 146,908 | 2 s |
| `TranslateRunsOut` | quick | the same | pass | 1,320,332 | 8 s |
| `TranslateNewer` | quick | a forwarder is newer than the backup | **`NoForeignData` breaks** | 125,639 | 2 s |
| `TranslateNewerOnly` | quick | the same | pass | 637,856 | 5 s |
| `TranslateVPC` | quick | an own address, two VMs of one VPC and one of another, restores | pass | 833,089 | 84 s |
| `TranslateVPCNoRestore` | quick | without a restore: another VPC not even by a late answer | pass | 63,366 | 3 s |
| `TranslateVPCNext` | quick | what comes late for the VM before | **`NotTheNext` breaks** | 15,074 | 1 s |
| `TranslateVPCBefore` | quick | a host that is cut off, and a forwarder with an old table | **`NotTheOneBefore` breaks** | 14,402 | 1 s |
| `CutOffMoveLarge` | full | a live move, 3 hosts, a lost host | pass | 609,107 | 16 s |
| `CutOffNextRunLarge` | full | the next run, 3 hosts, a lost host | pass | 202,109 | 7 s |
| `CutOffAllRuns` | full | a live move beside another VM, a lost host | pass | 2,046,291 | 52 s |
| `CutOffRestoreLarge` | full | two VMs on one host, a lost host, a restore | pass | 197,546 | 5 s |
| `CutOffMoveRestore` | full | a live move, a lost host, a restore | pass | 1,212,005 | 23 s |
| `CutOffNextRunRestore` | full | the next run, a lost host, a restore | pass | 595,290 | 12 s |
| `CutOffHandOverMove` | full | the interface passes on after a live move | pass | 1,224,342 | 33 s |
| `CutOffHandOverRestore` | full | the interface passes on, a lost host, a restore | pass | 1,158,706 | 22 s |
| `CutOffLeaveRestore` | full | a host is deleted and comes back, a restore | pass | 11,405 | 1 s |
| `CutOffLiveMove` | full | nothing waits for ever: a live move, a silent host | pass | 46,168 | 18 s |
| `CutOffLiveNextRun` | full | the same: the next run | pass | 15,228 | 7 s |
| `CutOffLiveRestore` | full | the same: a restore | pass | 5,492 | 2 s |
| `AddressReuseLarge` | full | 3 hosts, a restore | pass | 1,662,912 | 11 s |
| `TranslateLarge` | full | a piece, 3 hosts | pass | 958,288 | 28 s |
| `TranslateWholeRunsOut` | full | an own address: the wait for a forwarder ends | pass | 1,906,664 | 23 s |
| `TranslateWholeLarge` | full | an own address, 3 hosts | pass | 4,171,827 | 418 s |
| `TranslateLive` | full | nothing waits for ever | pass | 273,768 | 107 s |
| `TranslateWholeLive` | full | the same for an own address | pass | 301,208 | 110 s |
| `TranslateVPCRunsOut` | full | `TranslateVPC`, and the wait for a forwarder ends | pass | 1,760,193 | 134 s |
| `TranslateVPCLarge` | full | `TranslateVPC` with 3 hosts | pass | 26,107,555 | 94 min |
| `TranslateVPCLive` | full | `TranslateVPC`: nothing waits for ever | pass | 1,756,359 | 1,499 s |


The mutations take two to three minutes together. `check.sh` has the property that each must break:

| Mutation | What is dropped | Breaks |
|---|---|---|
| `byTime` | the limit alone answers a Fence | `AnswerHolds` |
| `saysFirst` | the old host confirms before the port is closed | `AnswerHolds` |
| `openAtAttach`, `forgetsSource`, `keepsHosts` | rules 1, 2 and 5 | `AnswerHolds` |
| `staleList` | rule 6 | `StaysSilent` |
| `leansSilently`, `backOnOldFacts`, `backWithOpenPort` | rule 3 | `NoOldPortBack` |
| `backBehind`, `ovnsWord`, `numbersGoOn` | rules 4 and 5 | `BackUpToDate` |
| `handsOverEarly` | rule 9 | `OneMachine` |
| `joinsAtOnce`, `joinsWithOpenPort` | rule 11 | `NoOldPortBack` |
| `waitsForAll` | a Fence waits for the other hosts, without a limit | `FenceEnds` |
| of `AddressReuse`: `givesAtOnce`, `ovnsWord`, `countsAtOnce`, `skipsSilently` | rules 7 and 8 | `NoOldRights` |
| `keepsHosts` | rule 5: the hosts of the backup count at once, and an address that is free there is given out | `NoOldRights` |
| `neverGivesUp` | rule 7 | `FreeAgain` |
| `chasesNewest` | rule 8 | `CountsAgain` |
| of `Translate`: `byTime`, `forwardersWord` | who has to say that it is closed | `OneUser` |
| `noHold`, `wholeNoHold`, `toOtherVPC`, `shared`, `goesOnAfterStart`, `deletedIsClean` | the time in which the outside forgets | `NoForeignData` |
| `deletesRunning`, `deletesRunningNoCheck`, `skipsRestore` | a host that is deleted, or silent since the restore before, is off | `NoForeignData` |
| `restsNot`, `wholeRestsNot`, `opensAtOnce` | after a restore, each forwarder has the new table before anybody gets a piece | `NoForeignData` |
| `listsAll`, `restoreNoCheck` | after a restore, forwarders keep out hosts that are not done | `NoForeignData` |
| `saysFirst`, `keepsAll` | closed first, then said, and nothing kept that the backup does not give | `SaysTrue` |
| `closesAll` | what the backup gives a host goes on there | `Quiet` |

One breaks nothing: with `forgetsClosed` the host does not remember that it closed a port, and everything still holds, as the state that it
reads never names a closed run again. The note on the host stays as a second guard.

## What is not in the models

- **Restarts of the provider, and changes of its leader**, are no step in `CutOff.tla`. Each of its steps starts from what is recorded, so a restart
  before any of them changes nothing. A write that a deposed leader still sends is there (`pend`).
- **Time.** A limit may be over at any moment, so nothing here depends on how it is set, and nothing says how long something takes.
- A host that is silent, or whose OVN hangs, needs no fault of its own for what must never happen: there, any step may stay away for ever. So those
  configurations have only the fault "dead", or none. The ones for what must happen in the end have the others.
- **Packets under way** when a port closes or a drop takes effect.
- Two VMs on the same host: they may reach each other, which the contract allows.
- A host that gets the underlay address of a dropped one. The dropped one would be heard again.
- A host that joins a VPC. It is like one that was without contact.
- An older version that arrives after a newer one, but for `staleList`: a host applies the newest there is.
- The provider's record and the object for the hosts are one write here. In the code they are two: record first.
- An interface of a VM that is given to another VM and back while the first one still has its delegation. The record of the interface
  has one holder at any time, so the first one asks for it like anybody else.
- **That a Fence is for all epochs up to one.** Here each run is over by itself, so the models do not show that a Fence of a target would end its
  source too. The tests of `pkg/fabric` do.
- What an interface has wrong: a record that cannot be read, or a delegation that cannot be. The tests have those.
- Delegated ranges of epochs. Core's models have them (`Delegation.tla`, `CellAnswers.tla`), and `eri/subject` keeps them.
- Who may commit after a restore: central's delegations say it, and a VM whose network the backup does not have gets no Commit through. Here any run may
  stay away, and one that commits has its network. The tests of `pkg/fabric` and `pkg/controller` have the others.
- `Detach`, security groups, load balancers and gateways.
- Of `Translate`: more than one piece. No rule for one looks at another.
  Which connections the outside has, only that it has some of a user. That a deleted host is really off. A forwarder's own memory of connections.
- Hosts or agents that lie. Hosts are trusted.
- Small numbers only: three hosts, three runs of two VMs and one restore at most, and not all of these at once.
