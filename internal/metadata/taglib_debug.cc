// file: internal/metadata/taglib_debug.cc
// guid: 48b9c2d8-717e-4c1e-a49e-cddc848465fb

//go:build native_taglib

#include <tdebuglistener.h>
#include <tstring.h>

extern "C" void goTagDebug(const char *);

namespace {
class LogListener final : public TagLib::DebugListener {
public:
    void printMessage(const TagLib::String &message) override {
        goTagDebug(message.to8Bit(true).c_str());
    }
};
}

extern "C" void installTagDebugListener() {
    static LogListener listener;
    TagLib::setDebugListener(&listener);
}
