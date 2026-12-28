# Protocol models (TLA+)

They answer two questions about the design of this provider, before there is code: when is a run of a VM cut off from the
network, and when may an address go to somebody else? Both are hard for the same reason. Each host has a complete OVN of its own and
follows the provider's state at its own pace, and **a receiver believes whatever host a packet comes from, as long as that host is in
its list**.

| Model | What it is about |
|---|---|
| `CutOff.tla` | one or two VMs, their runs, and the hosts: attach, commit, live move, withdraw, Fence; the old host closes the port (step 1), or the state for all others no longer has that host (step 2), and it is taken back in later; a network interface that passes to another VM; a host whose object is deleted, and that comes back; a restore of the provider's etcd. `MCCutOff.tla` has the runs that are checked |
| `AddressReuse.tla` | one address, or one tunnel number, with owners without an end: when it may be given out again |

## When a Fence is answered

**Once the run's own host confirmed that the port is closed, or once the drop of that host is recorded.** Nobody waits until the other hosts
applied the drop. That is what the contract asks for: in effect at the backend, and not at every host (`FenceResponse`).

**The gap.** If the old host did not confirm, but still runs, then the other hosts take packets of the old run until each applied the drop:
1 to 3 seconds with OVN, and more on a host with many VMs. `CutOffGap` shows it, and has to fail. The models show that this is all:

- There is no gap if the old host confirmed (`OnlyUnheard`), and it ends at each receiver that works (`SilentAtLast`).
- It does not come back (`StaysSilent`), also not after a restart, a restore, or when the host is taken in again.

**Why nobody waits for the others:** one host that fails at that moment would hold up the Fence. Without a limit for that, it would never be
answered (`waitsForAll`), and with one, every Fence of a lost rack would take that long.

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
| `NoOldRights`, `OneOwner` | a host that counts never has the old owner of an address when there is a new one; an address has one owner |
| `FreeAgain`, `CountsAgain` | an address that was given back becomes free; a host that is back counts again, however much changes meanwhile |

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
5. **After a restore of the provider's etcd** the state is not served, and no call is answered, before the cells were asked, also not with "I never
   knew this run" (`servesAtOnce`, `answersUnasked`). What the cells know to be over is cut off once more. A confirmation names the life
   of the etcd as well as the version, as versions are counted again (`numbersGoOn`).
6. **An agent starts from a fresh read.** From a replica that is behind, it would take a dropped host in again (`staleList`).
7. **An address is given out again once every host that counts confirmed that its old owner is gone** (`givesAtOnce`). This goes on in the
   background, with what the hosts say anyway. A host without contact is not waited for (`neverGivesUp`).
8. **"Up to date" is a fixed version**, from after the moment when the host was heard of again. If it were the newest one, a host would never
   catch up while others change things (`chasesNewest`). A host that was not waited for
   gets a note, before the address is given out (`HostState.spec.catchUp`). It counts once it has that version. Without the note nobody
   would know that it is behind (`skipsSilently`).
9. **A network interface passes to another VM once each run of the VM before is closed or cut off**, by the facts that answer a Fence
   (`handsOverEarly`). The epochs of two VMs say nothing about each other, so the record of the interface decides: it has one holder. It keeps
   its number, its MAC and its addresses, so nobody has to be waited for: a host that still knows the old place sends to a closed port.
10. **After a restore a run counts as over if its cell asked for its end**, also if the cell got no answer (`saysItRuns`). Its interface may have
    passed on by then. Core writes down that it wants an end before it asks (a `Fence`, or the deletion of the `NetworkAttachment`).
    A target of a live move that is over says nothing of the source, which goes on. But if the target was to be the active one, the source is
    over, also if its cell still says that it runs. So the cells say what a run was to be: that an earlier run is there does not
    show that the target was never on the network (`goesByEpochs`).
11. **A host that is new begins as dropped**, also one that was deleted and comes back (`joinsAtOnce`). It gets in once it applied the state, and
    with that closed each port that the state does not name: nobody else remembers those (`joinsWithOpenPort`).
12. **What is wrong with one interface after a restore holds only that one.** If the cells name two VMs for one interface, both are cut off, and
    the next run of either gets it (`servesBoth`). So `saysItRuns`, a cell that does not follow rule 10, breaks nothing any more: it costs these
    two VMs their network, and the others are served.

## Results

TLC 2.18, 4 workers, on a laptop that did other work too. "States" are distinct ones.

| Configuration | Set | What it has | Gives | States | Time |
|---|---|---|---|---|---|
| `CutOffTwoVMs` | quick | two VMs on one host, a receiver, a lost host | pass | 27,829 | 2 s |
| `CutOffMove` | quick | a live move, a lost host | pass | 49,489 | 3 s |
| `CutOffNextRun` | quick | the next run elsewhere, a lost host | pass | 18,331 | 1 s |
| `CutOffRestore` | quick | one run, a lost host, a restore | pass | 13,903 | 2 s |
| `CutOffHandOver` | quick | the network interface passes to another VM, a lost host | pass | 48,204 | 2 s |
| `CutOffLeave` | quick | a host is deleted with an open port and comes back, a lost host | pass | 213,493 | 5 s |
| `CutOffGap` | quick | that no receiver takes anything after the answer | **`NoGap` breaks** | 100 | 1 s |
| `CutOffLive` | quick | nothing waits for ever: two VMs, a silent host | pass | 18,048 | 9 s |
| `CutOffLiveFaults` | quick | the same: every fault | pass | 4,127 | 3 s |
| `CutOffLiveLeave` | quick | the same: a host is deleted and comes back | pass | 4,296 | 2 s |
| `AddressReuse`, `AddressReuseLive` | quick | 2 hosts, a restore | pass | 24,080 | 2 s, 14 s |
| `CutOffMoveLarge` | full | a live move, 3 hosts, a lost host | pass | 609,107 | 15 s |
| `CutOffNextRunLarge` | full | the next run, 3 hosts, a lost host | pass | 202,109 | 6 s |
| `CutOffAllRuns` | full | a live move beside another VM, a lost host | pass | 2,046,291 | 63 s |
| `CutOffRestoreLarge` | full | two VMs on one host, a lost host, a restore | pass | 1,760,531 | 36 s |
| `CutOffMoveRestore` | full | a live move, a lost host, a restore | pass | 4,792,416 | 119 s |
| `CutOffNextRunRestore` | full | the next run, a lost host, a restore | pass | 1,366,740 | 29 s |
| `CutOffHandOverMove` | full | the interface passes on after a live move | pass | 1,224,342 | 37 s |
| `CutOffHandOverRestore` | full | the interface passes on, a lost host, a restore | pass | 4,538,446 | 105 s |
| `CutOffLeaveRestore` | full | a host is deleted and comes back, a restore | pass | 230,496 | 5 s |
| `CutOffLiveMove` | full | nothing waits for ever: a live move, a silent host | pass | 46,168 | 26 s |
| `CutOffLiveNextRun` | full | the same: the next run | pass | 15,228 | 7 s |
| `CutOffLiveRestore` | full | the same: a restore | pass | 15,812 | 3 s |
| `AddressReuseLarge` | full | 3 hosts, a restore | pass | 1,649,600 | 12 s |


The mutations take two to three minutes together. `check.sh` has the property that each must break:

| Mutation | What is dropped | Breaks |
|---|---|---|
| `byTime` | the limit alone answers a Fence | `AnswerHolds` |
| `saysFirst` | the old host confirms before the port is closed | `AnswerHolds` |
| `openAtAttach`, `forgetsSource`, `answersUnasked` | rules 1, 2 and 5 | `AnswerHolds` |
| `staleList`, `servesAtOnce` | rules 6 and 5 | `StaysSilent` |
| `leansSilently`, `backOnOldFacts`, `backWithOpenPort` | rule 3 | `NoOldPortBack` |
| `backBehind`, `ovnsWord`, `numbersGoOn` | rules 4 and 5 | `BackUpToDate` |
| `handsOverEarly`, `servesBoth` | rules 9 and 12 | `OneMachine` |
| `saysItRuns` | rule 10 | nothing, by rule 12 |
| `goesByEpochs` | rule 10, for a target | `NoOldPortBack` |
| `joinsAtOnce`, `joinsWithOpenPort` | rule 11 | `NoOldPortBack` |
| `waitsForAll` | a Fence waits for the other hosts, without a limit | `FenceEnds` |
| of `AddressReuse`: `givesAtOnce`, `ovnsWord`, `countsAtOnce`, `skipsSilently` | rules 7 and 8 | `NoOldRights` |
| `claimsFromBackup` | after a restore the claims of the backup count | `OneOwner` |
| `neverGivesUp` | rule 7 | `FreeAgain` |
| `chasesNewest` | rule 8 | `CountsAgain` |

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
- What an interface has wrong but for two owners: a record that cannot be read, or a delegation that cannot be. The tests have those.
- Delegated ranges of epochs. Core's models have them (`Delegation.tla`, `CellAnswers.tla`), and `eri/subject` keeps them.
- A cell that does not answer after a restore. The state stays closed until it does, or an operator says that it is gone.
- `Detach`, security groups, load balancers and gateways.
- Hosts or agents that lie. Hosts are trusted.
- Small numbers only: three hosts, three runs of two VMs and one restore at most, and not all of these at once.
