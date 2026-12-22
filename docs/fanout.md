# Evaluating a build using multiple builders

A build is evaluated by a single instance of bonanza\_builder. For large
builds this process may run out of memory, or have more work than its
CPUs can process. Fan-out lets it hand a part of the work to other
builders that are idle. This does not affect the results of the build.

There is no option to enable this. A build fans out if the client
provides a set of hoisted keys, there is work that the builder is unable
to start right away, and another builder is idle. The first condition
exists because graphlets are only stored in the cache if such a set is
provided. Without it, a builder needs to look up the value of every key
that others evaluated. It is checked by `shouldFanOut()`.

## What it builds upon

All evaluation results are stored in the cache, under tags that are
derived from the values of the keys on which they depend. A result that
is found is therefore always valid, regardless of which builder stored
it. The set of hoisted keys causes a graphlet to contain the results of
all keys that are nested in it, so that finding one key provides the
results of many others.

Keys of functions that are not pure, such as ones that run actions, may
yield a different value every time they are evaluated. For those, storage
keeps the value that was written first. If a build is told that another
value was kept that describes a different outcome, it restarts
evaluation. Anything that does not depend on that value is obtained from
the cache.

## Potential fan-out cut points

Evaluating a build expands a graph of keys. The builder that receives the
build, its coordinator, may stop expanding it at keys of selected types,
and hand the part of the graph below to another builder. These keys are
called potential fan-out cut points, or cut points for short. They should
be expensive enough to make up for submitting a task, and there should be
many of them that can be evaluated independently. Their types have
`"isPotentialFanOutCutPoint": true` set in
`pkg/model/analysis/computer.json`.

Whether the graph is actually cut at such a key is decided at run time.
The main reasons for the coordinator not to do so are:

- The client did not provide a set of hoisted keys.
- The value of the key is present in the cache.
- One of its own goroutines is idle and its heap does not exceed the
  budget, or no other builder is idle.
- The key, or one on which it depends, failed to evaluate.
- Handing over the key would not lead to progress. This is the case if
  the key is part of a cycle, if another builder reported that it
  evaluated the key but its value can't be found, or if other builders
  repeatedly need a value that the coordinator already has.
- The key was part of two tasks that were started, but did not run to
  completion.

Keys that are not potential cut points are evaluated by every builder
that needs them and doesn't find them in the cache. If the same key is
needed by many cut points, it may thus be evaluated repeatedly. To
determine whether a type should be added to the list in `computer.json`,
evaluate a build using multiple builders, starting with an empty cache.
Take the sum of
`bonanza_evaluation_evaluated_keys_total{source="computed"}` across all
builders, and divide it by the value obtained when using a single one. A
type for which this exceeds 1.05 should be added, unless its keys are
cheap to evaluate compared to submitting a task.

Whether a key is a potential cut point is not part of any tag. The list
can be changed without invalidating the cache.

## Coordinator and tasks

The builder that receives the build is its coordinator. It evaluates the
build in the same way as if it were the only builder. When the value of a
potential cut point is not in the cache, it places it in a separate list:

- Its own goroutines take cut points from the front of the list. They
  process keys in the same order as they would have otherwise.
- A dispatcher takes cut points from the back of the list, but only if
  there are more than the idle goroutines can take. It submits these to
  the scheduler as a task.

A task is an action that is identical to that of the build, except that
it requests cut points and has the `fan_out` field set. The builder that
executes it:

- evaluates the cut points that are requested, and all keys that aren't
  potential cut points;
- looks up any other potential cut point in the cache. If it isn't there,
  keys depending on it can't be evaluated;
- never waits for other builders, and never submits tasks;
- completes once all requested cut points are evaluated, one of them
  fails, or no more progress can be made.

Tasks don't return values. They report which cut points could not be
evaluated, and which other cut points these need. The coordinator looks
up the ones that were evaluated in the cache. For the remaining ones, it
requests the cut points that are needed, and queues them again once those
are evaluated.

As only the coordinator waits, builders can't deadlock, even if there is
just one. Builders that execute tasks may each see only a part of a
cycle. They therefore report the cut points they need, as opposed to a
cycle. If the coordinator is left with nothing but blocked keys, it
evaluates the cut points on the cycle itself. Cycles are thus reported in
the same way as when using a single builder.

### Determining whether builders are idle

The coordinator does not know how many builders are idle, so it submits
tasks to find out:

- Initially there may be one task. Every time a task is started within
  five seconds, one more is permitted, up to the configured maximum.
- A task that isn't started by then is abandoned. No more tasks are
  permitted than are being executed at that point. After five seconds
  one more is attempted. This interval doubles every time a task is
  abandoned, up to one minute.

Cut points of a task that has not been started remain in the list. If all
other builders are busy, the coordinator evaluates them as early as it
would have without fan-out. If a task is started after the coordinator
started to evaluate one of its cut points, that cut point is evaluated
twice. This is counted by
`bonanza_evaluation_fan_out_duplicate_cut_points_total`.

The scheduler may still start a task after it has been abandoned. Every
task therefore has a deadline. If it has passed, the builder lets the
task fail without evaluating anything. This requires that the clocks of
builders are synchronized. If the clock of a builder is more than five
seconds ahead, all of its tasks fail, which the coordinator logs.

Tasks have a lower priority than builds, so that builders don't execute
them while other builds are queued.

## Memory use

Keys that a builder evaluated remain in memory until the build completes.
`heap_budget_bytes` can be used to limit this. It applies to both roles:

- Once the heap of the coordinator exceeds the budget, it no longer
  evaluates cut points itself. If no other builder is idle, it continues
  to do so, as the build would not complete otherwise.
- Builders that execute tasks keep the keys that were evaluated, together
  with everything else that is derived from the action. This is called a
  session. Subsequent tasks of the same build tend to need the same keys.
  If the heap exceeds the budget after completing a task, sessions are
  dropped, starting with the one that was used least recently.

Sessions are also dropped if they are not used for
`session_idle_timeout`, if the build restarts evaluation, and if the
builder starts to evaluate a build itself.

The budget should be well below the amount of memory that is available.
It does not affect work that is in progress.

## Using a single value for every key

If two builders evaluate the same key of a function that is not pure at
the same time, they may use different values. Results that depend on these
are stored separately, so this does not lead to incorrect results.
However, the coordinator would be unable to find results that are based
on a value that differs from its own.

If storage kept a value that another builder wrote, a task restarts using
that value before it completes, just like builds do. Tasks report which
values they used. For every key, the coordinator
records the value it uses itself, or otherwise the first one that is
reported. In the latter case it also uses that value once it needs the key
itself, so that it is able to find the results that are based on it. If
another value is used later, the two are compared:

- If they describe the same outcome, nothing happens.
- If the coordinator used a value that describes a success while the other
  one describes a failure, it continues to use its own.
- Otherwise, evaluation is restarted. All builders then obtain the value
  that storage kept. Tasks that are being executed are not waited for. The
  attempt number that is part of every task ensures that sessions of the
  previous attempt are not used.

The same value never causes evaluation to be restarted more than once.
`maximum_superseded_evaluation_restarts` limits the total number of
restarts, regardless of their cause.

If a cut point was reported as evaluated, but can't be found in the
cache, the coordinator evaluates it itself. This ensures that the build
completes, even if tags expire, or if values are the same outcome but not
identical. It is counted by
`bonanza_evaluation_fan_out_cut_points_not_found_total`.

## Failures

| Event | Result |
| --- | --- |
| A cut point fails to evaluate | The coordinator evaluates the cut point itself, as the failure may be caused by a value that the build does not use. If it fails as well, the build fails in the same way as when using a single builder. |
| A builder disappears | Its cut points are queued again. Cut points that were part of two such tasks are evaluated by the coordinator. |
| No builder starts a task | The task is abandoned. |
| Builders reject the certificate of the coordinator | This is logged once. The build continues using a single builder. |
| The coordinator disappears | The build fails, as is the case when using a single builder. |

## Configuration

Builders between which work is divided need to have the following in
common:

- `platform_private_keys`, as the scheduler uses these to group workers.
  Tasks are submitted using the first one.
- `cache_tag_signature_private_key`, as builders can't find each other's
  results otherwise.
- `client_certificate_verifier` must accept the certificate in
  `execution_client_certificate_chain`. In the demo deployment, this is
  achieved by adding it to `client_certificate_authorities`.

`worker_id` must be different for every builder. The `fan_out` option of
bonanza\_builder contains limits. All of these have a default value.

The demo deployment launches two builders. The number of keys that are
being evaluated by other builders is displayed by `bonanza_bazel build`
using 👷.

## Measurements

To be added.

## Limitations

- Keys that are part of queries are not potential cut points.
- Keys that are requested by the build are not handed to others, unless
  they are potential cut points.
- A cut point needs to fit in the memory of a single builder.
- The list of potential cut points, the size of tasks and the time to
  wait for a task to be started are first guesses.

## Future work

- **Conflicts.** Send conflicts to tasks that are being executed, or
  provide tasks with the values that the coordinator recorded. Only
  discard results that depend on the value, instead of restarting. Cancel
  tasks right away when restarting. Let storage keep a log of values that
  were not kept, and obtain conflicts from there.
- **Lookups.** Let tasks return references of values, so that the
  coordinator does not need to look them up. Let builders with a session
  obtain keys in advance.
- **Scheduling.** Let the scheduler prefer builders that have a session of
  the build, report how many builders are idle, and divide builders fairly
  between builds. Evaluate cut points depth first, so that fewer keys
  need to be kept in memory.
- **Memory.** Bound the amount of memory that is used by a single task.
- **Testing.** Replay the order in which tasks completed.
