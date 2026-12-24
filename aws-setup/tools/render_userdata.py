#!/usr/bin/env python3
"""Render the user data from a CloudFormation template of this kit.

    tools/render_userdata.py TEMPLATE OUTDIR

Resolves the intrinsic functions used in the two UserData properties
(Fn::Base64, Fn::Join, Fn::Sub, Fn::FindInMap, Ref) with parameter
defaults and placeholder resource IDs, and writes to OUTDIR:

    core-user-data.yaml, worker-user-data.yaml   the #cloud-config documents
    core/<path>, worker/<path>                    every write_files entry, decoded

It also checks that each document is below EC2's 16 KB user data limit.
Used by tools/validate.sh; needs PyYAML.
"""

import base64
import os
import re
import sys

import yaml


class Loader(yaml.SafeLoader):
    pass


def _tag(name):
    def construct(loader, node):
        if isinstance(node, yaml.ScalarNode):
            value = loader.construct_scalar(node)
        elif isinstance(node, yaml.SequenceNode):
            value = loader.construct_sequence(node, deep=True)
        else:
            value = loader.construct_mapping(node, deep=True)
        if name == "Ref":
            return {"Ref": value}
        if name == "GetAtt" and isinstance(value, str):
            value = value.split(".", 1)
        return {"Fn::" + name: value}

    return construct


for _name in ("Ref", "Sub", "Join", "FindInMap", "GetAtt", "Base64", "If",
              "Equals", "Not", "And", "Or", "Condition", "Select", "Split"):
    Loader.add_constructor("!" + _name, _tag(_name))

PSEUDO = {
    "AWS::StackName": "bonanza",
    "AWS::Region": "eu-west-1",
    "AWS::AccountId": "123456789012",
    "AWS::Partition": "aws",
}


def resolve(value, template):
    params = template["Parameters"]

    def ref(name):
        if name in PSEUDO:
            return PSEUDO[name]
        if name in params:
            return str(params[name].get("Default", "placeholder-" + name))
        return name.lower() + "-0123456789abcdef0"

    if isinstance(value, dict) and len(value) == 1:
        (fn, arg), = value.items()
        if fn == "Ref":
            return ref(arg)
        if fn == "Fn::Base64":
            return base64.b64encode(resolve(arg, template).encode()).decode()
        if fn == "Fn::Join":
            sep, parts = arg
            return sep.join(resolve(p, template) for p in parts)
        if fn == "Fn::FindInMap":
            m, k1, k2 = arg
            return template["Mappings"][m][k1][k2]
        if fn == "Fn::Sub":
            text, local = (arg, {}) if isinstance(arg, str) else arg

            def sub(match):
                name = match.group(1)
                if name.startswith("!"):
                    return "${" + name[1:] + "}"
                if name in local:
                    return resolve(local[name], template)
                return ref(name.split(".")[0])

            return re.sub(r"\$\{([^}]+)\}", sub, text)
        raise SystemExit("unsupported intrinsic in UserData: " + fn)
    if isinstance(value, str):
        return value
    raise SystemExit("unsupported UserData value: %r" % (value,))


def main():
    template_path, outdir = sys.argv[1:3]
    with open(template_path) as f:
        template = yaml.load(f, Loader=Loader)
    resources = template["Resources"]
    sources = {}
    if "CoreInstance" in resources:
        sources["core"] = resources["CoreInstance"]["Properties"]["UserData"]
    if "WorkerLaunchTemplate" in resources:
        sources["worker"] = resources["WorkerLaunchTemplate"]["Properties"]["LaunchTemplateData"]["UserData"]
    if "Instance" in resources:  # cloudformation/dev-host.yaml
        sources["dev"] = resources["Instance"]["Properties"]["UserData"]
    ok = True
    for role, userdata in sources.items():
        text = base64.b64decode(resolve(userdata, template)).decode()
        size = len(text.encode())
        print("%s user data: %d bytes (EC2 limit 16384)" % (role, size))
        if size > 16384:
            ok = False
        path = os.path.join(outdir, role + "-user-data.yaml")
        with open(path, "w") as f:
            f.write(text)
        doc = yaml.safe_load(text)
        for entry in doc.get("write_files", []):
            content = entry.get("content", "")
            if entry.get("encoding") == "b64":
                content = base64.b64decode(content).decode()
            target = os.path.join(outdir, role, entry["path"].lstrip("/"))
            os.makedirs(os.path.dirname(target), exist_ok=True)
            with open(target, "w") as f:
                f.write(content)
    sys.exit(0 if ok else 1)


if __name__ == "__main__":
    main()
