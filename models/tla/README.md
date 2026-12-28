# Protocol models (TLA+)

They answer two questions about the design of this provider, before there is code: when is a run of a VM really cut off from the
network, and when may an address go to somebody else? Both are hard for the same reason. Each host has a complete OVN of its own and
follows the provider's state at its own pace, and **a receiver believes whatever host a packet comes from, as long as that host is in
its list**.

| Model | What it is about |
|---|---|
| `CutOff.tla` | one or two VMs, their runs, and the hosts: attach, commit, live move, withdraw, Fence; the old host closes the port (step 1), or all others drop that host (step 2) and take it back in later; restarts, and a restore of the provider's etcd. `MCCutOff.tla` has the runs that are checked |
| `AddressReuse.tla` | one address, or one tunnel number, with owners without an end: when it may be given out again |

## Running

```
./check.sh quick      # with every change of what is modelled here
./check.sh            # everything
./check.sh mutations  # each drops one rule and must break its property
./run.sh MCCutOff CutOffMove -difftrace   # one configuration
```

They need `tlc` (2.18 was used). `check.sh` knows what each configuration has to give: `pass`, or the property that has to break.
`TLC_WORKERS`, `TLC_HEAP` (3g) and `TLC_OFFHEAP` (2g) set what it takes.

## What holds

| Property | In words |
|---|---|
| `CutOff` | once a Fence or a Withdraw was answered, no receiver that the provider counts as following takes a packet of that run |
| `OnlyUnheard` | nobody else does either, but for a receiver that has not applied the drop. This is what the contract allows (`FenceResponse`) |
| `NoOldPortBack` | a host that takes part has no port open of a run that is over |
| `DropHasReason` | a host is dropped only for a run that it did not close |
| `FenceEnds`, `WithdrawEnds` | every Fence is answered, whatever is away. A Withdraw waits for its own host at most |
| `HostComesBack`, `FollowsAgain` | a host that works takes part again, and counts as following again, by itself |
| `SilentAtLast`, `ServesAgain` | each receiver that works drops the old run in the end; the state is served again after a restore |
| `NoOldRights`, `OneOwner` | a host that counts never has the old owner of an address when there is a new one; an address has one owner |
| `FreeAgain`, `CountsAgain` | an address that was given back becomes free; a host that is back counts again, however much changes meanwhile |

## What the models found

Each was missing in the design, or too loose there. The rule is in the model now, and the mutation shows that it is needed.

1. **A port opens only when the provider's state names this host for this run**, not at `Attach`. Else a run that nobody committed is on the
   network, and a Fence of it has no host to ask (`openAtAttach`).
2. **The source of a live move stays on record until it is closed.** `Promote` moves the place to the target. A Fence of the source must still
   know that its port may be open (`forgetsSource`).
3. **A Fence that relies on a drop which is there already has to say so in the host's record.** Else the host is taken back in for the first
   Fence while the second relies on the drop. Taking it back is a write on the version that was read, and needs each of these runs to be
   confirmed as closed (`leansSilently`, `backOnOldFacts`, `backTooEarly`).
4. **After a restore of the provider's etcd** the state is not served, and no call is answered, before the cells were asked, also not with "I never
   knew this run" (`servesAtOnce`, `answersUnasked`). What the cells know to be over is cut off once more. A confirmation names the life
   of the etcd as well as the version, as versions are counted again (`numbersGoOn`).
5. **"Up to date" is a fixed version**, from after the moment when the host was heard of again. If it were the newest one, a host would never
   catch up while others change things (`chasesNewest`). And what was given back before that moment does not wait for the host: one that comes
   and goes would hold it up for ever (`waitsForTheLate`).
6. **An agent starts from a fresh read.** From a replica that is behind, it would take a dropped host in again (`staleList`).

## When a Fence may be answered

The design said: once step 2 "is recorded and sent out". Nobody can see that something was sent out, so this means "recorded".

| Rule | Gives | Checked by |
|---|---|---|
| recorded | the letter of the contract, which speaks of the backend and not of each host. But a receiver takes packets of the old run until it applied the drop: 1 to 3 seconds with OVN, more on a host with many VMs | `CutOffRecorded` breaks `CutOff`; `CutOffRecordedLetter` and `CutOffRecordedLive` pass |
| **confirmed** (what the other configurations use) | no receiver that follows takes anything after the answer | all others |

So: **a Fence is answered when the run's own host confirmed that the port is closed, or when the host is dropped and each other host that
follows confirmed that the drop is in effect.** A host that does not confirm within the limit is no longer waited for. It counts as not
following until it caught up. The limit never stands in for the word of the old host (`byTime`).

"In effect" is more than OVN's own word, which comes before the kernel forgot its flows (`ovnsWord`). "Closed" is said after it was done (`saysFirst`).

## Results

TLC 2.18, 4 workers, on a laptop that did other work too. "States" are distinct ones.

| Configuration | Set | What it has | Gives | States | Time |
|---|---|---|---|---|---|
| `CutOffTwoVMs` | quick | two VMs on one host, a receiver, a lost host, 1 restart | pass | 222,260 | 7 s |
| `CutOffRestart` | quick | the same with 2 restarts | pass | 66,249 | 3 s |
| `CutOffMove` | quick | a live move, a lost host, 1 restart | pass | 975,328 | 23 s |
| `CutOffNextRun` | quick | the next run elsewhere, a lost host, 1 restart | pass | 232,278 | 6 s |
| `CutOffRestore` | quick | one run, a lost host, 1 restart, 1 restore | pass | 178,215 | 5 s |
| `CutOffLive` | quick | nothing waits for ever: two VMs, a silent host | pass | 29,444 | 23 s |
| `CutOffLiveRestart` | quick | the same: every fault, 1 restart | pass | 35,090 | 18 s |
| `CutOffRecorded` | quick | a Fence is answered once the drop is recorded | **`CutOff` breaks** | 254 | 2 s |
| `CutOffRecordedLetter` | quick | the same, against the contract's words | pass | 47,544 | 3 s |
| `AddressReuse`, `AddressReuseLive` | quick | 2 hosts, 1 restart, 1 restore | pass | 53,020 | 2 s, 9 s |
| `CutOffMoveLarge` | full | a live move, 3 hosts, a lost host | pass | 5,359,613 | 92 s |
| `CutOffNextRunLarge` | full | the next run, 3 hosts, a lost host, 1 restart | pass | 9,500,904 | 169 s |
| `CutOffRestoreLarge` | full | two VMs on one host, 1 restore | pass | 4,017,537 | 49 s |
| `CutOffMoveRestore` | full | a live move, 1 restore | pass | 35,246,427 | 511 s |
| `CutOffLiveMove` | full | nothing waits for ever: a live move, a silent host | pass | 207,440 | 201 s |
| `CutOffLiveRestore` | full | the same: 1 restore | pass | 100,068 | 26 s |
| `CutOffRecordedLive` | full | the same: the rule "recorded" | pass | 31,748 | 22 s |
| `AddressReuseLarge` | full | 3 hosts, 1 restart, 1 restore | pass | 3,346,920 | 31 s |

The mutations take 30 seconds together. Each breaks the property that `check.sh` names:

| Mutation of `CutOff` | What is dropped | Breaks |
|---|---|---|
| `byTime` | the limit alone answers a Fence | `CutOff` |
| `ovnsWord` | a receiver confirms on OVN's word, before the kernel forgot its flows | `CutOff` |
| `saysFirst` | the old host confirms before the port is closed | `CutOff` |
| `forgetsSource`, `openAtAttach`, `staleList` | see 2, 1 and 6 above | `CutOff` |
| `servesAtOnce`, `answersUnasked`, `numbersGoOn` | see 4 | `CutOff` |
| `backTooEarly`, `backOnOldFacts`, `leansSilently` | see 3 | `NoOldPortBack` |
| `neverGivesUp` | a receiver that is away is waited for without a limit | `FenceEnds` |

| Mutation of `AddressReuse` | What is dropped | Breaks |
|---|---|---|
| `givesAtOnce` | an address goes to the next owner before the hosts confirmed | `NoOldRights` |
| `ovnsWord` | as above | `NoOldRights` |
| `countsAtOnce` | a host counts again as soon as it is heard of | `NoOldRights` |
| `claimsFromBackup` | after a restore the claims of the backup count | `OneOwner` |
| `neverGivesUp`, `waitsForTheLate` | a host that is away, or that comes and goes, is waited for | `FreeAgain` |
| `chasesNewest` | up to date means the newest version | `CountsAgain` |


One is not needed by itself: with `forgetsClosed` the host does not remember that it closed a port, and everything still holds, as the state that it
reads never names a closed run again. The note on the host stays as a second guard.

## What is not in the models

- **Time.** A limit may be over at any moment, so nothing here depends on how it is set, and nothing says how long something takes.
- A host that is silent, or whose OVN hangs, needs no fault of its own for what must never happen: there, any step may stay away for ever. So those
  configurations have only the fault "dead", or none. The ones for what must happen in the end have the others.
- **Packets under way** when a port closes or a drop takes effect.
- Two VMs on the same host: they may reach each other, which the contract allows.
- A host that gets the underlay address of a dropped one. The dropped one would be heard again.
- A host that joins a VPC. It is like one that was without contact.
- An older version that arrives after a newer one, but for `staleList`: a host applies the newest there is.
- The provider's record and the object for the hosts are one write here. In the code they are two: record first.
- Delegated ranges of epochs. Core's models have them (`Delegation.tla`, `CellAnswers.tla`), and `eri/subject` keeps them.
- A cell that does not answer after a restore. The state stays closed until it does, or an operator says that it is gone.
- `Detach`, security groups, load balancers and gateways.
- Hosts or agents that lie. Hosts are trusted.
- Small numbers only: three hosts, two runs, two restarts and one restore at most, and not all of these at once.
