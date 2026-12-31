#include <unistd.h>

#include <cstdio>
#include <string>

// Runs a program that is part of the runfiles directory of this one.
int main(int argc, char **argv) {
  if (argc != 2) return 1;
  std::string path = std::string(argv[0]) + ".runfiles/" + argv[1];
  execl(path.c_str(), path.c_str(), nullptr);
  std::perror(path.c_str());
  return 1;
}
