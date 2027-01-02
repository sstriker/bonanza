# instrument.py <tree> <B|L>: MEASUREMENT ONLY. Adds measure.go and its call sites to a tree.
import sys,re
root,v=sys.argv[1:]; d=root+'/pkg/model/evaluation/'
open(d+'measure.go','w').write(open('/home/user/m151/measure.go').read())
def sub(p,pairs):
    s=open(p).read()
    for a,b in pairs:
        assert s.count(a)==1,(p,a,s.count(a)); s=s.replace(a,b)
    open(p,'w').write(s)
total='rc.completedKeys.count' if v=='B' else 'rc.completedKeysCount'
obs=f'measureObserve(rc.evaluatableKeysCount+rc.blockedKeys.count+rc.evaluatingKeys.count, rc.evaluatedKeys.count+rc.uploadingKeys.count, rc.completedKeys.count, {total})\n'
p=[('	rc.evaluatingKeys.pushLast(ks)\n	ks.currentEvaluationStart','	rc.evaluatingKeys.pushLast(ks)\n	measurePopped.Add(1)\n	'+obs+'	ks.currentEvaluationStart'),
   ('	rc.uploadingKeys.pushLast(ks)\n','	rc.uploadingKeys.pushLast(ks)\n	measureUploads.Add(1)\n	'+obs),
   ('	value, err := rc.base.ComputeValue(ctx, key, e)\n','	measureComputeCalls.Add(1)\n	value, err := rc.base.ComputeValue(ctx, key, e)\n	if err == nil {\n		measureComputed.Add(1)\n	}\n')]
if v=='B': p+=[('		rc.keys[keyReference] = ks\n		rc.enqueue','		rc.keys[keyReference] = ks\n		measureCreated.Add(1)\n		rc.enqueue'),('	rc.completedKeys.init()\n	return rc\n','	rc.completedKeys.init()\n	measureReset()\n	return rc\n')]
else: p+=[('		rc.residentKeys.addUnevaluatedLocked(ks, requester)\n','		measureCreated.Add(1)\n		rc.residentKeys.addUnevaluatedLocked(ks, requester)\n'),('	rc.completedKeys.init(keyListCompleted)\n	return rc\n','	rc.completedKeys.init(keyListCompleted)\n	measureReset()\n	return rc\n'),
   ('			if err := rc.uploadedKeysWait.Wait(','			measurePaused.Add(1)\n			if err := rc.uploadedKeysWait.Wait(')]
sub(d+'recursive_computer.go',p)
sub(d+'executor.go',[('			result.SetOutcomesReference(resultPatcher.AddDecodableReference(capturedEvaluations).Build())\n',
 '			log.Printf("MEASURE outcomes %s count %d", capturedEvaluations.Value.LocalReference, len(outcomes.Message))\n			result.SetOutcomesReference(resultPatcher.AddDecodableReference(capturedEvaluations).Build())\n'),
 ('	"errors"\n','	"errors"\n	"log"\n')])
s=open(d+'BUILD.bazel').read(); i=s.index('"message_description.go"')
s=s[:i]+'"measure.go",\n        '+s[i:]; open(d+'BUILD.bazel','w').write(s)
