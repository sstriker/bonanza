#include "pkg/bazelclient/embeddedmodules/tests/cc_dynamic_linking/top.h"

#include "pkg/bazelclient/embeddedmodules/tests/cc_dynamic_linking/lib/base.h"

int top() { return base() + 2; }
