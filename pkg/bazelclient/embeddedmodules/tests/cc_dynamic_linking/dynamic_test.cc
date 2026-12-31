#include <cstring>

#include "pkg/bazelclient/embeddedmodules/tests/cc_dynamic_linking/lib/greeting.h"
#include "pkg/bazelclient/embeddedmodules/tests/cc_dynamic_linking/top.h"

int main() {
  return top() == 42 && std::strcmp(greeting(), "hello") == 0 ? 0 : 1;
}
