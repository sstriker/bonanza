# Make variables that are set through --define. These are kept separate
# from the ones in TemplateVariableInfo, as they take precedence over any
# variables provided by toolchains.
CommandLineMakeVariablesInfo = provider(fields = ["variables"])
