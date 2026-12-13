load("@bazel_tools//fragments:fragment_info.bzl", "FragmentInfo")
load("@bazel_tools//workspace_status:workspace_status.bzl", "WorkspaceStatusInfo")
load(
    "//:exports.bzl",
    "DefaultInfo",
    "PlatformInfo",
    "SymlinkEntry",
    "TemplateVariableInfo",
    "runfiles",
)

def _wrap_actions(actions, bin_dir, label):
    def actions_declare_shareable_artifact(path, artifact_root = None):
        if artifact_root and artifact_root != bin_dir:
            fail("artifact_root %s is not equal to bin_dir %s, which is not supported by this implementation" % (artifact_root, bin_dir))

        expected_path_prefix = label.workspace_root + "/"
        if label.package:
            expected_path_prefix += label.package
            expected_path_prefix += "/"
        if not path.startswith(expected_path_prefix):
            fail("path %s does not start with %s, which is not supported by this implementation" % (path, expected_path_prefix))

        return actions.declare_file(path.removeprefix(expected_path_prefix))

    def actions_run_shell(*, command, arguments = [], **kwargs):
        actions.run(
            executable = "/bin/bash",
            arguments = ["-c", command, ""] + arguments,
            **kwargs
        )

    actions_fields = {
        field: getattr(actions, field)
        for field in dir(actions)
    } | {
        "declare_shareable_artifact": actions_declare_shareable_artifact,
        "run_shell": actions_run_shell,
    }
    return struct(**actions_fields)

def _maybe_add_ctx_fragments(ctx_fields, fragments):
    if fragments:
        ctx_fields["fragments"] = struct(**{
            fragment.label.name: fragment[FragmentInfo]
            for fragment in fragments
        })

def _to_symlink_entry_depset(v):
    if type(v) != "depset":
        return depset([
            SymlinkEntry(
                path = path,
                target_file = target_file,
            )
            for path, target_file in v.items()
        ])
    return v

def _expand_make_variables(command, get_value):
    result = ""
    state = 0
    variable_name = ""
    for c in command.elems():
        if state == 0:
            if c == "$":
                state = 1
            else:
                result += c
        elif state == 1:
            if c == "(":
                state = 2
            elif c == "$":
                result += c
                state = 0
            else:
                result += get_value(c)
                state = 0
        elif state == 2:
            if c == ")":
                result += get_value(variable_name)
                variable_name = ""
                state = 0
            else:
                variable_name += c
        else:
            fail("bad state")

    if state != 0:
        fail("command terminates in the middle of a $ sequence")
    return result

def _get_make_variables(attr, is_rule):
    """Returns the make variables of a rule or aspect.

    Make variables such as BINDIR and COMPILATION_MODE are provided by
    the targets in the "__default_toolchains" attribute that is injected
    into rules and aspects. For rules, the targets in the "toolchains"
    attribute are taken into account as well. Aspects don't have such an
    attribute, as public attributes of aspects are parameters. If the
    rule or aspect has no "__default_toolchains" attribute, None is
    returned.
    """
    if not hasattr(attr, "__default_toolchains"):
        return None

    # TODO: Also provide GENDIR, variables specified using --define, and
    # ones provided by the toolchains of the rule or aspect.
    var = {}
    for toolchain in attr.__default_toolchains:
        var |= toolchain[TemplateVariableInfo].variables
    if is_rule:
        for toolchain in getattr(attr, "toolchains", []):
            var |= toolchain[TemplateVariableInfo].variables
    return var

def _add_common_ctx_fields(ctx_fields, ctx, is_rule):
    """Adds fields to ctx that are shared by rules and aspects."""

    # TODO: Implement coverage instrumentation.
    def ctx_coverage_instrumented(target = None):
        return False

    ctx_fields["coverage_instrumented"] = ctx_coverage_instrumented

    # If the rule or aspect depends on one or more fragments, an
    # attribute with name "__fragments" of type attr.label_list() is
    # injected. The default value of this attribute will refer to
    # targets offering a FragmentInfo. Make these available through
    # ctx.configuration and ctx.fragments.
    if hasattr(ctx.attr, "__configuration"):
        ctx_fields["configuration"] = ctx.attr.__configuration[FragmentInfo]
    _maybe_add_ctx_fragments(ctx_fields, getattr(ctx.attr, "__fragments", []))

    # Files containing the workspace status, used for stamping.
    if hasattr(ctx.attr, "__workspace_status"):
        workspace_status = ctx.attr.__workspace_status[WorkspaceStatusInfo]
        ctx_fields["info_file"] = workspace_status.info_file
        ctx_fields["version_file"] = workspace_status.version_file

    # If the rule or aspect has a default exec group, expose its
    # toolchains through ctx.toolchains.
    if "" in ctx.exec_groups:
        ctx_fields["toolchains"] = ctx.exec_groups[""].toolchains

    # If the rule or aspect has an attribute "__default_toolchains", we
    # should add ctx.var containing all make variables such as BINDIR
    # and COMPILATION_MODE. With those variables in place, we may also
    # provide ctx.expand_make_variables().
    var = _get_make_variables(ctx.attr, is_rule)
    if var != None:
        def ctx_expand_make_variables(attribute_name, command, additional_substitutions):
            def get_value(variable_name):
                if variable_name in additional_substitutions:
                    return additional_substitutions[variable_name]
                return var[variable_name]

            return _expand_make_variables(command, get_value)

        ctx_fields["expand_make_variables"] = ctx_expand_make_variables
        ctx_fields["var"] = var

    # Even though most rules and aspects depend on the target platform
    # in an indirect way (e.g., through toolchain resolution), only the
    # ones that call ctx.target_platform_has_constraint() depend on the
    # actual definition of the target platform.
    if hasattr(ctx.attr, "__target_platform"):
        def ctx_target_platform_has_constraint(constraintValue):
            return ctx.attr.__target_platform[PlatformInfo].constraints.get(
                constraintValue.constraint.label,
                constraintValue.constraint.default_constraint_value,
            ) == constraintValue.label

        ctx_fields["target_platform_has_constraint"] = ctx_target_platform_has_constraint

def _file_execpath(f):
    return f.path

def _file_rootpath(f):
    return f.short_path

def _file_rlocationpath(f):
    # Files in external repositories have a short path of the form
    # "../repo/path", while files in the main repository have a short
    # path relative to the root of the main repository.
    short_path = f.short_path
    if short_path.startswith("../"):
        return short_path[3:]
    return "_main/" + short_path

# Location functions supported by $(...) directives, mapping to a
# function that computes the path of a file, and whether the directive
# may expand to multiple files. ctx.expand_location() and
# ctx.resolve_command() expand $(location) to exec paths.
_LOCATION_FUNCTIONS = {
    "execpath": (_file_execpath, False),
    "execpaths": (_file_execpath, True),
    "location": (_file_execpath, False),
    "locations": (_file_execpath, True),
    "rlocationpath": (_file_rlocationpath, False),
    "rlocationpaths": (_file_rlocationpath, True),
    "rootpath": (_file_rootpath, False),
    "rootpaths": (_file_rootpath, True),
}

def _expand_location_directives(input, expand_directive):
    """Replaces $(...) directives in a string.

    expand_directive is called with the contents of each $(...)
    directive. It returns the replacement string, or None if the
    directive needs to be left alone (e.g., because it is a make
    variable). Escaped dollar signs ("$$") are preserved, so that they
    can be processed by make variable expansion later on.
    """
    parts = []
    pos = 0
    for _ in range(len(input)):
        start = input.find("$", pos)
        if start < 0:
            break
        if input[start + 1:start + 2] == "(":
            end = input.find(")", start + 2)
            if end < 0:
                break
            replacement = expand_directive(input[start + 2:end])
            parts.append(input[pos:start] if replacement != None else input[pos:end + 1])
            if replacement != None:
                parts.append(replacement)
            pos = end + 1
        else:
            parts.append(input[pos:start + 2])
            pos = start + 2
    parts.append(input[pos:])
    return "".join(parts)

def _get_label_list_attr(attr, name):
    # Attributes having the right name, but a type other than
    # attr.label_list() must be ignored. Targets that are not
    # configured don't have any files.
    #
    # Unlike Bazel, attr.label() attributes having a user defined
    # transition are not ignored, as their values are lists as well.
    value = getattr(attr, name, None)
    if type(value) != "list":
        return []
    return [v for v in value if hasattr(v, "files")]

def _get_output_locations(ctx):
    """Returns the files to which labels of predeclared outputs expand."""
    locations = {}
    for output_name in dir(ctx.outputs):
        output = getattr(ctx.outputs, output_name)
        if type(output) == type([]):
            for o in output:
                locations[o.label] = ([o], None)
        elif output != None:
            # Optional attr.output() attributes that are not set
            # are None.
            locations[output.label] = ([output], None)
    return locations

def _get_location_paths(directive, relative_to, locations, location_functions):
    """Returns the paths to which the contents of a $(...) directive expand.

    locations maps labels to the files they expand to, and the
    executable to use if the label expands to multiple files in a
    context where only a single file is permitted. If the directive is
    not a location function, None is returned.
    """
    function_name, separator, label_str = directive.partition(" ")
    if not separator or function_name not in location_functions:
        return None
    get_path, multiple = location_functions[function_name]

    label = relative_to.relative(label_str.strip())
    if label not in locations:
        fail("label %s in $(%s) is not declared as a prerequisite of this rule" % (label, directive))
    files, executable = locations[label]

    if multiple:
        if not files and executable:
            files = [executable]
    elif executable and len(files) != 1:
        files = [executable]

    # Like Bazel, consider files that have the same path to be the
    # same (e.g., because a target is built in multiple configurations).
    paths = sorted({get_path(f): None for f in files})
    if not paths:
        fail("label %s in $(%s) expression expands to no files" % (label, directive))
    if not multiple and len(paths) != 1:
        fail("label %s in $(%s) expression expands to %d files, please use $(%ss %s) instead" % (label, directive, len(paths), function_name, label_str))
    return paths

# Characters that Bazel does not consider to require any quoting when
# expanding $(location) and similar functions. Strings starting with a
# tilde do need to be quoted.
_SHELL_SAFE_CHARACTERS = "@%-_+:,./~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

def _shell_quote(s):
    if s and not s.startswith("~") and all([c in _SHELL_SAFE_CHARACTERS for c in s.elems()]):
        return s
    return "'" + s.replace("'", "'\\''") + "'"

def _tokenize(s):
    """Splits a string into tokens, using the subset of the Bourne shell's syntax that Bazel uses for attributes such as args."""
    tokens = []
    token = None
    quote = None
    escaped = False
    for c in s.elems():
        if escaped:
            # Between double quotes, backslashes only escape
            # backslashes and double quotes.
            if quote and c != "\\" and c != quote:
                token += "\\"
            token += c
            escaped = False
        elif c == "\\" and quote != "'":
            token = token or ""
            escaped = True
        elif quote:
            if c == quote:
                quote = None
            else:
                token += c
        elif c == "'" or c == "\"":
            token = token or ""
            quote = c
        elif c == " " or c == "\t":
            if token != None:
                tokens.append(token)
                token = None
        else:
            token = (token or "") + c
    if escaped:
        fail("backslash at end of string: %s" % s)
    if quote:
        fail("unterminated quotation: %s" % s)
    if token != None:
        tokens.append(token)
    return tokens

# Location functions supported by the args attribute of tests. As tests
# are executed from within the runfiles directory, $(location) expands
# to root paths instead of exec paths.
_TEST_ARGS_LOCATION_FUNCTIONS = _LOCATION_FUNCTIONS | {
    "location": _LOCATION_FUNCTIONS["rootpath"],
    "locations": _LOCATION_FUNCTIONS["rootpaths"],
}

def _get_test_args_locations(ctx):
    """Returns the files to which labels in the args attribute of a test expand.

    These are the predeclared outputs of the test and the targets in the
    attributes that Bazel considers. Targets in srcs expand to all of
    their files, while ones in the other attributes expand to their
    executable if they have one.
    """
    locations = _get_output_locations(ctx)
    for attr_name in ["srcs", "deps", "implementation_deps", "data", "tools"]:
        targets = getattr(ctx.attr, attr_name, None)
        if type(targets) != type([]):
            continue
        for target in targets:
            # Skip strings and targets that are not configured.
            if not hasattr(target, "files"):
                continue
            executable = target.files_to_run.executable
            if attr_name != "srcs" and executable:
                files = [executable]
            else:
                files = target.files.to_list()

            # Targets that are referenced through an alias can be
            # referred to by either label. Targets may be listed by
            # multiple attributes.
            labels = [target.original_label]
            if target.label != target.original_label:
                labels.append(target.label)
            for label in labels:
                previous_files, _ = locations.get(label, ([], None))
                locations[label] = (previous_files + files, None)
    return locations

def expand_test_args(ctx, args):
    """Expands the args attribute of a test to the arguments to pass to it.

    Like Bazel, location functions and make variables are expanded in a
    single pass, after which every element is split into tokens.
    """

    # Like Bazel, only flatten the files of the test's dependencies if
    # there is anything to expand.
    locations = {}
    if any(["$(" in arg for arg in args]):
        locations = _get_test_args_locations(ctx)

    var = _get_make_variables(ctx.attr, is_rule = True) or {}

    def get_value(name):
        paths = _get_location_paths(name, ctx.label, locations, _TEST_ARGS_LOCATION_FUNCTIONS)
        if paths != None:
            return " ".join([_shell_quote(path) for path in paths])
        if name not in var:
            fail("$(%s) not defined" % name)
        value = var[name]
        if "$" in value:
            # Bazel expands the values of make variables
            # recursively.
            fail("TODO: expand value %s of make variable $(%s) recursively" % (repr(value), name))
        return value

    return [
        token
        for arg in args
        for token in _tokenize(_expand_make_variables(arg, get_value))
    ]

def _wrap_rule_ctx(ctx):
    def _expand_location(input, targets = [], label_dict = {}):
        locations = {
            label: (files, None)
            for label, files in label_dict.items()
        }
        for target in targets:
            locations[target.original_label] = (
                target.files.to_list(),
                target.files_to_run.executable,
            )
        locations |= _get_output_locations(ctx)

        def expand_directive(directive):
            paths = _get_location_paths(directive, ctx.label, locations, _LOCATION_FUNCTIONS)
            return " ".join(paths) if paths != None else None

        return _expand_location_directives(input, expand_directive)

    def ctx_expand_location(input, targets = []):
        return _expand_location(input, targets)

    def ctx_resolve_command(command = "", attribute = None, expand_locations = False, make_variables = None, tools = [], label_dict = {}, execution_requirements = {}):
        if expand_locations:
            command = _expand_location(command, tools, label_dict)
        if make_variables != None:
            command = _expand_make_variables(command, lambda variable_name: make_variables[variable_name])

        # Tools need to be provided to the action as inputs, including
        # their runfiles.
        resolved_inputs = depset(transitive = [
            f
            for tool in tools
            for f in [tool.files, tool[DefaultInfo].default_runfiles.files]
        ]).to_list()
        return resolved_inputs, ["/bin/bash", "-c", command], []

    def ctx_runfiles(files = [], transitive_files = None, collect_data = False, collect_default = False, symlinks = {}, root_symlinks = {}, skip_conflict_checking = False):
        # skip_conflict_checking is an undocumented argument that is
        # used by rules_shell. Runfiles objects are never checked for
        # conflicts upon creation, so it can be ignored.
        direct = runfiles(
            files = depset(direct = files, transitive = [transitive_files] if transitive_files else []),
            symlinks = _to_symlink_entry_depset(symlinks),
            root_symlinks = _to_symlink_entry_depset(root_symlinks),
        )
        if not collect_data and not collect_default:
            return direct

        # Bazel collects DefaultInfo.data_runfiles if collect_data is
        # set, and DefaultInfo.default_runfiles if collect_default is
        # set. As DefaultInfo does not distinguish between the two,
        # both options behave identically.
        #
        # The default outputs of "data" are collected as well, which
        # corresponds to Bazel's behavior when
        # --incompatible_always_include_files_in_data is set.
        #
        # Like Bazel, place the collected runfiles before the ones
        # provided explicitly.
        data = _get_label_list_attr(ctx.attr, "data")
        return runfiles(
            files = depset(transitive = [dep.files for dep in data]),
        ).merge_all(
            [
                dep.default_runfiles
                for dep in data +
                           _get_label_list_attr(ctx.attr, "srcs") +
                           _get_label_list_attr(ctx.attr, "deps")
            ] + [direct],
        )

    ctx_fields = {
        field: getattr(ctx, field)
        for field in dir(ctx)
    } | {
        "actions": _wrap_actions(ctx.actions, ctx.bin_dir, ctx.label),
        "build_file_path": ctx.label.package + "/BUILD",
        "expand_location": ctx_expand_location,
        "genfiles_dir": ctx.bin_dir,
        "resolve_command": ctx_resolve_command,
        "runfiles": ctx_runfiles,
        "workspace_name": "_main",
    }

    _add_common_ctx_fields(ctx_fields, ctx, is_rule = True)
    return struct(**ctx_fields)

def invoke_rule(fn, ctx):
    return fn(_wrap_rule_ctx(ctx))

def _wrap_subrule_ctx(ctx, fragments):
    ctx_fields = {
        field: getattr(ctx, field)
        for field in dir(ctx)
    } | {
        "actions": _wrap_actions(ctx.actions, None, ctx.label),
    }

    _maybe_add_ctx_fragments(ctx_fields, fragments)

    return struct(**ctx_fields)

def invoke_subrule(fn, ctx, *args, __fragments = [], **kwargs):
    return fn(_wrap_subrule_ctx(ctx, __fragments), *args, **kwargs)

def _wrap_aspect_ctx(ctx):
    ctx_fields = {
        field: getattr(ctx, field)
        for field in dir(ctx)
    } | {
        "actions": _wrap_actions(ctx.actions, ctx.bin_dir, ctx.label),
        "build_file_path": ctx.label.package + "/BUILD",
        "genfiles_dir": ctx.bin_dir,
        "workspace_name": "_main",
    }
    _add_common_ctx_fields(ctx_fields, ctx, is_rule = False)

    # Provide ctx.rule.var, containing the make variables of the rule
    # target to which the aspect is applied.
    rule_var = _get_make_variables(ctx.rule.attr, is_rule = True)
    if rule_var != None:
        ctx_fields["rule"] = struct(**({
            field: getattr(ctx.rule, field)
            for field in dir(ctx.rule)
        } | {
            "var": rule_var,
        }))

    return struct(**ctx_fields)

def invoke_aspect(fn, target, ctx):
    return fn(target, _wrap_aspect_ctx(ctx))
