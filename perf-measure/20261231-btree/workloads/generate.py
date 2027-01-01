# generate.py <output directory>: creates the "stress" (20,000 files) and "globs" (40,000 files) workloads.
# Copy bazelrc.in to .bazelrc in each, with the seed filled in and the paths adjusted.
import os, sys
here = os.path.dirname(os.path.abspath(__file__))
for name, dirs in ("stress", 100), ("globs", 200):
    root = os.path.join(sys.argv[1], name)
    for d in range(dirs):
        p = os.path.join(root, "data", "dir_%03d" % d)
        os.makedirs(os.path.join(p, "sub"))
        for f in range(200):
            with open(os.path.join(p, "sub" if f % 2 else "", "source_file_%03d.txt" % f), "w") as o:
                o.write("%d %d\n" % (d, f))
    os.makedirs(os.path.join(root, "platforms"))
    for src, dst in ("BUILD.data", "data/BUILD.bazel"), ("BUILD.platforms", "platforms/BUILD.bazel"), ("MODULE", "MODULE.bazel"):
        with open(os.path.join(here, name + "." + src)) as i, open(os.path.join(root, dst), "w") as o:
            o.write(i.read())
