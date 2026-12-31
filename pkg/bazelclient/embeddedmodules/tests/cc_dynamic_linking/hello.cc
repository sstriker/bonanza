#include <cstdio>

#include "pkg/bazelclient/embeddedmodules/tests/cc_dynamic_linking/lib/greeting.h"

int main() { std::printf("%s\n", greeting()); }
