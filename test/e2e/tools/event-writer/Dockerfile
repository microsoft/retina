FROM mcr.microsoft.com/windows/servercore:ltsc2022@sha256:bd297a590b34334c6985e02727de43f3bdb9b7e4b0eed94c847321424f7f849a As base

COPY ./install-ebpf-xdp.ps1 ./install-ebpf-xdp.ps1
COPY ./x64/Release/bpf_event_writer.sys ./bpf_event_writer.sys
COPY ./x64/Release/event_writer.exe ./event_writer.exe
COPY ./event-writer-helper.bat ./event-writer-helper.bat