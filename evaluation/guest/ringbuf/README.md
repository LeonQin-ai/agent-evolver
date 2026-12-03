# Light Agent C11 ring buffer experiment

This trusted guest suite compiles the Light Agent ring buffer, links a separately compiled fixture and runs four probes. The fixture covers FIFO and capacity, reuse after index wrap, a throughput workload of 2,097,152 enqueues and 2,097,152 dequeues, and a proposed empty-pop behavior.

The historical failure case models a known baseline limitation for this demonstration. The current implementation preserves the caller's previous output value when an empty pop returns zero. The proposed behavior clears the output pointer. This is a proposed API change for the experiment. It came from inspecting the source and is independent of production incident data.

## Guest image

Preinstall a C11 compiler available at `/usr/bin/cc`, Python at `/usr/bin/python3` and GNU time at `/usr/bin/time` in the immutable guest image. Install `run_suite.py` and `probe.c` together under `/opt/evolver/ringbuf` as root-owned files. The trusted host copies `suite.json` into its evaluator configuration separately. Set the guest configuration at `/etc/evolver-suite.json` to the following.

```json
{"argv":["/usr/bin/python3","/opt/evolver/ringbuf/run_suite.py"]}
```

The sandbox sets its source directory to `/work/source`. Include `backend/src/infra/ringbuf.c` and `backend/include/infra/ringbuf.h` in the candidate archive. The suite compiles and runs within a guest temporary directory. Guest stdout consists of a single JSON document with `cases` and `gates`, compatible with the experiment runner.

The compiler warnings gate uses `-Wall -Wextra -Werror`. A monotonic clock measures the end-to-end probe invocation, while GNU time provides child CPU time and peak RSS. These probes invoke no model or runtime tools.

The C fixture and candidate functions share a process. The demonstration validates ordinary behavior for benign candidates. It cannot independently attest security policy or permissions, so both gates explicitly fail and the evaluator keeps the artifact ineligible for release.

To smoke-test the fixture directly on Linux with an operator-trusted source tree, run the following from the Agent Evolver project. Use Firecracker for candidate code.

```sh
python3 evaluation/guest/ringbuf/run_suite.py --source ../light-agent
python3 -B -m unittest discover -s evaluation/guest/ringbuf -v
```
