DIR=/home/user/m151/ws/bonanza; TARGETS=${BONTARGETS:-//cmd/bonanza_builder}
reset_ws() { (cd $DIR && git checkout -q pkg); }
edit_ws() { echo "# Edit." >> $DIR/pkg/model/analysis/BUILD.bazel; }
