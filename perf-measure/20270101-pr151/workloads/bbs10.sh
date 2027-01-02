DIR=/home/user/m151/ws/bbs10; TARGETS=//...
reset_ws() { python3 -c "
import json; m=json.load(open('/home/user/m151/ws/bbs10/meta.json')); p='/home/user/m151/ws/bbs10/'+m['edit_build_file']; s=open(p).read(); open(p,'w').write(s.replace('    stamp = \"edit\",\n',''))"; }
edit_ws() { python3 -c "
import json; m=json.load(open('/home/user/m151/ws/bbs10/meta.json')); p='/home/user/m151/ws/bbs10/'+m['edit_build_file']; s=open(p).read(); o='    name = \"%s\",\n'%m['edit_name']; assert s.count(o)==1; open(p,'w').write(s.replace(o,o+'    stamp = \"edit\",\n'))"; }
