#include <cstdio>

#include "pkg/bazelclient/embeddedmodules/tests/cc_dynamic_linking/top.h"

int main() { std::printf("%d\n", top()); }
